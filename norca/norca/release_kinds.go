// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"reflect"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
)

// Releases and their revisions are custom objects of two built-in kinds of
// the group rigger.norca.io. The first release operation registers the kinds
// (and updates them after an upgrade changed them); they and their
// objects can't be written through the generic object API, only through the
// Release endpoint, which applies its own ACL checks. Reading them through
// the object API works as for every kind.

const (
	// releaseDriftInterval is how often the leader checks the deployed
	// releases for drift.
	releaseDriftInterval = 5 * time.Minute
)

// releaseKindSchema is the JSON Schema of release objects.
const releaseKindSchema = `{
  "type": "object",
  "properties": {
    "spec": {
      "type": "object",
      "properties": {
        "pack": {"type": "object"},
        "description": {"type": "string"},
        "revision": {"type": "integer", "minimum": 0},
        "maxHistory": {"type": "integer", "minimum": 1},
        "atomic": {"type": "boolean"}
      }
    },
    "status": {
      "type": "object",
      "properties": {
        "phase": {"type": "string"},
        "revision": {"type": "integer", "minimum": 0},
        "resources": {"type": "array", "items": {"type": "object"}},
        "conditions": {"type": "array", "items": {"type": "object"}}
      }
    }
  }
}`

// releaseRevisionKindSchema is the JSON Schema of revision objects.
const releaseRevisionKindSchema = `{
  "type": "object",
  "properties": {
    "spec": {
      "type": "object",
      "required": ["release", "revision", "action", "content"],
      "properties": {
        "release": {"type": "string"},
        "revision": {"type": "integer", "minimum": 1},
        "action": {"type": "string", "enum": ["install", "upgrade", "rollback"]},
        "rollbackOf": {"type": "integer", "minimum": 0},
        "pack": {"type": "object"},
        "values": {"type": "object"},
        "variablesSchemas": {"type": "array", "items": {"type": "object"}},
        "sources": {
          "type": "array",
          "items": {
            "type": "object",
            "required": ["kind", "source", "signed"],
            "properties": {
              "kind": {"type": "string", "enum": ["registry", "published", "git", "oci", "local"]},
              "source": {"type": "string"},
              "version": {"type": "string"},
              "signed": {"type": "boolean"}
            },
            "additionalProperties": false
          }
        },
        "resources": {"type": "array", "items": {"type": "object"}},
        "content": {"type": "string"},
        "contentDigest": {"type": "string"}
      }
    },
    "status": {
      "type": "object",
      "properties": {"phase": {"type": "string"}}
    }
  }
}`

// builtinReleaseKinds returns the built-in object kinds of releases.
func builtinReleaseKinds() []*structs.ObjectKind {
	return []*structs.ObjectKind{
		{
			Group:       structs.ReleaseObjectGroup,
			Kind:        structs.ReleaseKind,
			Description: "Installation of a pack (built in, managed by the release API)",
			Namespaced:  true,
			Schema:      releaseKindSchema,
			Columns: []*structs.ObjectKindColumn{
				{Name: "Pack", Path: "spec.pack.name"},
				{Name: "Version", Path: "spec.pack.version"},
				{Name: "Revision", Path: "status.revision"},
				{Name: "Phase", Path: "status.phase"},
				{Name: "Drifted", Path: "status.conditions[?type=='Drifted'].status"},
			},
		},
		{
			Group:       structs.ReleaseObjectGroup,
			Kind:        structs.ReleaseRevisionKind,
			Description: "Immutable revision of a pack release (built in, managed by the release API)",
			Namespaced:  true,
			Schema:      releaseRevisionKindSchema,
			Rules: []*structs.ObjectKindRule{{
				Expression: "!has(oldSelf) || self.spec == oldSelf.spec",
				Message:    "revisions are immutable",
			}},
			Columns: []*structs.ObjectKindColumn{
				{Name: "Release", Path: "spec.release"},
				{Name: "Revision", Path: "spec.revision"},
				{Name: "Action", Path: "spec.action"},
				{Name: "Pack", Path: "spec.pack.name"},
				{Name: "Phase", Path: "status.phase"},
			},
		},
	}
}

// isReleaseObjectKind reports whether the kind is a release kind: it and
// its objects are built in and can't be written through the generic object
// API. The other kinds of the group (the registries and the operations of
// Rigger) have rules of their own (isManagedObjectKind).
func isReleaseObjectKind(group, kind string) bool {
	return structs.IsReleaseObjectKind(group, kind)
}

// releaseManager holds the leader-side state of release operations.
type releaseManager struct {
	srv    *Server
	logger hclog.Logger

	// lock guards busy, the releases with a running operation, kindsReady,
	// term and ended.
	lock       sync.Mutex
	busy       map[string]struct{}
	kindsReady bool

	// term is the leadership term operations start in, nil while this
	// server is not the leader; ended are the terms ended since the last
	// one began (release_leader.go, review finding ATM-12).
	term  *releaseTerm
	ended []*releaseTerm

	// claims are the resources release operations and passes of the tenant
	// operator are writing now (resource_claims.go).
	claims *resourceClaims
}

func newReleaseManager(srv *Server, logger hclog.Logger) *releaseManager {
	return &releaseManager{
		srv:    srv,
		logger: logger.Named("release"),
		busy:   make(map[string]struct{}),
		claims: newResourceClaims(),
	}
}

// acquire marks an operation on the release as running. It fails with 409
// Conflict if another operation is running.
func (m *releaseManager) acquire(namespace, name string) (func(), error) {
	key := namespace + "/" + name
	m.lock.Lock()
	defer m.lock.Unlock()
	if _, ok := m.busy[key]; ok {
		return nil, structs.NewReleaseConflictError("another operation on release %q in namespace %q is running", name, namespace)
	}
	m.busy[key] = struct{}{}
	return func() {
		m.lock.Lock()
		delete(m.busy, key)
		m.lock.Unlock()
	}, nil
}

// isBusy reports whether an operation on the release is running.
func (m *releaseManager) isBusy(namespace, name string) bool {
	m.lock.Lock()
	defer m.lock.Unlock()
	_, ok := m.busy[namespace+"/"+name]
	return ok
}

// ensureKinds registers the built-in kinds, or updates them if they differ
// from the built-in definitions. It runs on the leader.
func (m *releaseManager) ensureKinds() error {
	m.lock.Lock()
	ready := m.kindsReady
	m.lock.Unlock()
	if ready {
		return nil
	}
	if err := m.srv.registerKinds(builtinReleaseKinds()); err != nil {
		return err
	}

	m.lock.Lock()
	m.kindsReady = true
	m.lock.Unlock()
	return nil
}

// resetKinds makes the next ensureKinds check the kinds again, e.g. after a
// leadership change or a snapshot restore.
func (m *releaseManager) resetKinds() {
	m.lock.Lock()
	m.kindsReady = false
	m.lock.Unlock()
}

func objectKindDefinitionEqual(a, b *structs.ObjectKind) bool {
	return a.Description == b.Description &&
		a.Namespaced == b.Namespaced &&
		a.Schema == b.Schema &&
		reflect.DeepEqual(a.Rules, b.Rules) &&
		reflect.DeepEqual(a.Columns, b.Columns)
}

// releaseLeaderLoop runs on the leader: it marks operations interrupted by
// a leader change as failed and checks the releases for drift periodically.
// The built-in kinds are registered by the first release operation, so that
// clusters without releases don't list them.
//
// Operations of an earlier term of this server stop first: they hold their
// releases busy until they have, and failInterrupted leaves busy releases.
func (s *Server) releaseLeaderLoop(stopCh chan struct{}) {
	m := s.releases
	m.resetKinds()
	if !m.waitEndedTerms(stopCh) {
		return
	}
	_ = panics.Pass(m.logger, "release_interrupted", func() error {
		m.failInterrupted()
		return nil
	})

	// Spread the drift checks of several leaders.
	timer := time.NewTimer(releaseDriftInterval/2 + rand.N(releaseDriftInterval/2))
	defer timer.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-timer.C:
		}
		_ = panics.Pass(m.logger, "release_drift", func() error {
			m.checkAllDrift()
			return nil
		})
		timer.Reset(releaseDriftInterval)
	}
}

// releaseInterruptedMessage is the error of an operation that a leader
// change interrupted, in the release and in the revision it was writing.
const releaseInterruptedMessage = "the operation was interrupted by a leader change"

// failInterrupted marks releases whose operation was interrupted by a
// leader change as failed, so that they can be operated on again, and the
// revision the operation was writing.
func (m *releaseManager) failInterrupted() {
	snap, err := m.srv.State().Snapshot()
	if err != nil {
		return
	}
	iter, err := snap.CustomObjects(nil, structs.ReleaseObjectGroup, structs.ReleaseKind, structs.AllNamespacesSentinel, state.SortDefault)
	if err != nil {
		return
	}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		obj := raw.(*structs.CustomObject)
		rel, err := structs.ReleaseFromObject(obj)
		if err != nil {
			continue
		}
		switch rel.Status.Phase {
		case structs.ReleasePhaseApplying, structs.ReleasePhaseRollingBack, structs.ReleasePhaseUninstalling:
		default:
			continue
		}
		if m.isBusy(rel.Namespace, rel.Name) {
			continue
		}
		rel.Status.Phase = structs.ReleasePhaseFailed
		if rel.Status.LastOperation != nil {
			rel.Status.LastOperation.Error = releaseInterruptedMessage
			rel.Status.LastOperation.EndTime = time.Now().UTC().Format(time.RFC3339)
		}
		written, err := m.writeRelease(rel, obj.ModifyIndex)
		if err != nil {
			m.logger.Warn("failed to mark interrupted release operation as failed",
				"namespace", rel.Namespace, "release", rel.Name, "error", err)
			continue
		}
		m.failInterruptedRevision(written)
	}
}

// failInterruptedRevision marks the revision an interrupted operation of
// rel was writing failed. The operation stops at its next write and records
// no result (ATM-12), so the revision stayed pending in the history for
// good, next to a release marked failed; a later apply of the same inputs
// then looked like a second change of the release. A revision that has a
// result is left as it is.
func (m *releaseManager) failInterruptedRevision(rel *structs.Release) {
	last := rel.Status.LastOperation
	if last == nil || last.Revision == 0 {
		return
	}
	snap, err := m.srv.State().Snapshot()
	if err != nil {
		return
	}
	obj, err := snap.CustomObjectByName(nil, structs.ReleaseObjectGroup, structs.ReleaseRevisionKind,
		rel.Namespace, structs.ReleaseRevisionObjectName(rel.Name, last.Revision))
	if err != nil || obj == nil {
		return
	}
	rev, err := structs.ReleaseRevisionFromObject(obj)
	if err != nil || rev.Status == nil {
		return
	}
	switch rev.Status.Phase {
	case structs.ReleasePhasePending, structs.ReleasePhaseApplying:
	default:
		return
	}
	rev.Status.Phase = structs.ReleasePhaseFailed
	rev.Status.Message = releaseInterruptedMessage
	if _, err := m.writeRevision(rev, rel, obj.ModifyIndex); err != nil {
		m.logger.Warn("failed to mark the revision of an interrupted release operation as failed",
			"namespace", rel.Namespace, "release", rel.Name, "revision", rev.Revision, "error", err)
	}
}

// writeRelease writes a release object with check-and-set on expected (0:
// the release must not exist). It returns the written release.
func (m *releaseManager) writeRelease(rel *structs.Release, expected uint64) (*structs.Release, error) {
	spec, status, err := rel.ObjectParts()
	if err != nil {
		return nil, err
	}
	obj := &structs.CustomObject{
		ID:         rel.ID,
		Group:      structs.ReleaseObjectGroup,
		Kind:       structs.ReleaseKind,
		Namespace:  rel.Namespace,
		Name:       rel.Name,
		ManagedBy:  structs.ReleaseManagedBy,
		Spec:       spec,
		Status:     status,
		CreateTime: rel.CreateTime,
	}
	if obj.ID == "" {
		obj.ID = uuid.Generate()
	}
	written, err := m.writeObject(obj, expected)
	if err != nil {
		return nil, err
	}
	return structs.ReleaseFromObject(written)
}

// writeRevision writes a revision object.
func (m *releaseManager) writeRevision(rev *structs.ReleaseRevision, owner *structs.Release, expected uint64) (*structs.ReleaseRevision, error) {
	spec, status, err := rev.ObjectParts()
	if err != nil {
		return nil, err
	}
	obj := &structs.CustomObject{
		ID:        uuid.Generate(),
		Group:     structs.ReleaseObjectGroup,
		Kind:      structs.ReleaseRevisionKind,
		Namespace: rev.Namespace,
		Name:      structs.ReleaseRevisionObjectName(rev.Release, rev.Revision),
		Labels:    map[string]string{structs.ReleaseLabel: rev.Release},
		ManagedBy: structs.ReleaseManagedBy,
		Owners: []*structs.ObjectOwnerReference{{
			Kind:      structs.ReleaseKindRef,
			Namespace: owner.Namespace,
			Name:      owner.Name,
			ID:        owner.ID,
		}},
		Spec:   spec,
		Status: status,
	}
	written, err := m.writeObject(obj, expected)
	if err != nil {
		return nil, err
	}
	out, err := structs.ReleaseRevisionFromObject(written)
	if err != nil {
		return nil, err
	}
	out.Resources = rev.Resources
	return out, nil
}

// writeObject validates an object of a built-in kind against its schema and
// rules and writes it with check-and-set on expected. The caller has
// authorized the write.
func (m *releaseManager) writeObject(obj *structs.CustomObject, expected uint64) (*structs.CustomObject, error) {
	snap, err := m.srv.State().Snapshot()
	if err != nil {
		return nil, err
	}
	kind, err := snap.ObjectKindByName(nil, obj.Group, obj.Kind)
	if err != nil {
		return nil, err
	}
	if kind == nil {
		return nil, fmt.Errorf("built-in object kind %s is not registered yet", obj.KindRef())
	}
	existing, err := snap.CustomObjectByName(nil, obj.Group, obj.Kind, obj.Namespace, obj.Name)
	if err != nil {
		return nil, err
	}
	switch {
	case existing == nil && expected != 0:
		return nil, structs.NewObjectConflictError("%s %q does not exist", obj.KindRef(), obj.Name)
	case existing != nil && existing.ModifyIndex != expected:
		return nil, structs.NewObjectConflictError("%s %q has modify index %d, expected %d",
			obj.KindRef(), obj.Name, existing.ModifyIndex, expected)
	}

	now := time.Now().UnixNano()
	if obj.Spec, err = structs.NormalizeObjectMap(obj.Spec); err != nil {
		return nil, err
	}
	if obj.Status, err = structs.NormalizeObjectMap(obj.Status); err != nil {
		return nil, err
	}
	obj.ModifyTime = now
	obj.Generation = 1
	if obj.CreateTime == 0 {
		obj.CreateTime = now
	}
	operation := objectOperationCreate
	if existing != nil {
		operation = objectOperationUpdate
		obj.ID = existing.ID
		obj.CreateTime = existing.CreateTime
		obj.CreateIndex = existing.CreateIndex
		obj.ModifyIndex = existing.ModifyIndex
		obj.Generation = existing.Generation
		if !structs.ObjectMapsEqual(existing.Spec, obj.Spec) {
			obj.Generation++
		}
		obj.Finalizers = existing.Finalizers
		obj.DeletionTime = existing.DeletionTime
	}

	co := &CustomObject{srv: m.srv}
	w := &objectWrite{args: &structs.GenericRequest{}}
	if err := co.validateObject(kind, obj, existing, operation, w); err != nil {
		return nil, err
	}

	req := &structs.CustomObjectUpsertStateRequest{
		Object:              obj,
		ExpectedModifyIndex: expected,
		WriteRequest:        structs.WriteRequest{Region: m.srv.Region()},
	}
	_, index, err := m.srv.raftApply(structs.CustomObjectUpsertRequestType|structs.IgnoreUnknownTypeFlag, req)
	if err != nil {
		return nil, err
	}
	obj.ModifyIndex = index
	if existing == nil {
		obj.CreateIndex = index
	}
	return obj, nil
}

// deleteObject deletes an object of a built-in kind.
func (m *releaseManager) deleteObject(kind, namespace, name string) error {
	return m.deleteObjectAt(kind, namespace, name, 0)
}

// deleteObjectAt deletes an object of a built-in kind, with expected (not
// 0) only while it has that modify index.
func (m *releaseManager) deleteObjectAt(kind, namespace, name string, expected uint64) error {
	req := &structs.CustomObjectDeleteStateRequest{
		Group:               structs.ReleaseObjectGroup,
		Kind:                kind,
		Namespace:           namespace,
		Name:                name,
		ExpectedModifyIndex: expected,
		WriteRequest:        structs.WriteRequest{Region: m.srv.Region()},
	}
	_, _, err := m.srv.raftApply(structs.CustomObjectDeleteRequestType|structs.IgnoreUnknownTypeFlag, req)
	return err
}

// releaseObject returns the object and the typed view of a release, or nil.
func releaseObject(snap *state.StateSnapshot, namespace, name string) (*structs.CustomObject, *structs.Release, error) {
	obj, err := snap.CustomObjectByName(nil, structs.ReleaseObjectGroup, structs.ReleaseKind, namespace, name)
	if err != nil || obj == nil {
		return nil, nil, err
	}
	rel, err := structs.ReleaseFromObject(obj)
	if err != nil {
		return nil, nil, err
	}
	return obj, rel, nil
}

// releaseRevisions returns the revisions of a release, oldest first.
func releaseRevisions(snap *state.StateSnapshot, namespace, name string) ([]*structs.ReleaseRevision, error) {
	iter, err := snap.CustomObjectsByLabel(nil, structs.ReleaseLabel, name, state.SortDefault)
	if err != nil {
		return nil, err
	}
	var out []*structs.ReleaseRevision
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		obj := raw.(*structs.CustomObject)
		if obj.Group != structs.ReleaseObjectGroup || obj.Kind != structs.ReleaseRevisionKind || obj.Namespace != namespace {
			continue
		}
		rev, err := structs.ReleaseRevisionFromObject(obj)
		if err != nil {
			return nil, err
		}
		out = append(out, rev)
	}
	sortRevisions(out)
	return out, nil
}

func sortRevisions(revs []*structs.ReleaseRevision) {
	for i := 1; i < len(revs); i++ {
		for j := i; j > 0 && revs[j].Revision < revs[j-1].Revision; j-- {
			revs[j], revs[j-1] = revs[j-1], revs[j]
		}
	}
}

// releaseRevision returns a revision with its decoded resources, or nil.
func releaseRevision(snap *state.StateSnapshot, namespace, name string, revision uint64) (*structs.ReleaseRevision, uint64, error) {
	obj, err := snap.CustomObjectByName(nil, structs.ReleaseObjectGroup, structs.ReleaseRevisionKind,
		namespace, structs.ReleaseRevisionObjectName(name, revision))
	if err != nil || obj == nil {
		return nil, 0, err
	}
	rev, err := structs.ReleaseRevisionFromObject(obj)
	if err != nil {
		return nil, 0, err
	}
	if rev.Resources, err = structs.DecodeReleaseResources(rev.Spec.Content); err != nil {
		return nil, 0, err
	}
	return rev, obj.ModifyIndex, nil
}

// errReleaseObjectKind is the error of a write of the generic object API
// to a release kind or to an object of one.
func errReleaseObjectKind(group, kind string) error {
	return structs.NewErrRPCCodedf(http.StatusBadRequest,
		"the kind %s and its objects are built in and managed by the release API", structs.ObjectKindRef(group, kind))
}

// jsonEqual reports whether two values have the same JSON encoding.
func jsonEqual(a, b any) bool {
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(ab) == string(bb)
}

// recordEvent writes an event to the object event log of a release, so
// that operations, test results and drift show up next to the release.
// It is best effort. A message that is too long is cut where its reader sees
// it (operatorMessage; review finding MUK-37).
func (m *releaseManager) recordEvent(namespace, name, eventType, reason, message string, meta map[string]string) {
	snap, err := m.srv.State().Snapshot()
	if err != nil {
		return
	}
	obj, err := snap.CustomObjectByName(nil, structs.ReleaseObjectGroup, structs.ReleaseKind, namespace, name)
	if err != nil || obj == nil {
		return
	}
	ev := &structs.ObjectEvent{Type: eventType, Reason: reason, Message: operatorMessage(message), Meta: meta}
	if _, err := m.srv.recordObjectEvents(obj, []*structs.ObjectEvent{ev}, structs.ReleaseManagedBy); err != nil {
		m.logger.Debug("failed to record release event", "release", name, "error", err)
	}
}
