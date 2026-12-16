// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	norcaversion "github.com/bacanoo-io/norca/norca/version"
	"github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/fetch"
)

// The check of stacks: a client that runs many stacks (the GitOps of the
// deployer) asks which of them changed since the servers applied them
// last, and sends only those. The servers keep a record of each stack
// (structs.RiggerStackRecord), written with the start and the end of each
// of its operations in the same Raft apply; the check compares it with
// what the client would send, and renders nothing.

// riggerCheckMaxStacks is the most stacks one check holds.
const riggerCheckMaxStacks = api.RiggerStackCheckMax

// riggerCheckTooMany is the refusal of a check of more stacks.
const riggerCheckTooMany = "a check holds at most 1000 stacks; send several"

// RiggerStackCheck is a stack a check asks about: its namespace (empty: the
// namespace of the request), its name, the digest of its package and the
// hash of its values (api.RiggerValuesHash).
type RiggerStackCheck struct {
	Namespace     string
	Stack         string
	PackageDigest string
	ValuesHash    string
}

// RiggerStackCheckResult is the answer for a stack: api.RiggerCheckUnchanged,
// or api.RiggerCheckSend with a reason; without one for a stack the token
// may not plan.
type RiggerStackCheckResult struct {
	Namespace string
	Stack     string
	Answer    string
	// Reason is one of the api.RiggerCheckReason values; failed also for a
	// last apply that skipped a release to remove, without prune, until an
	// apply with prune removes it.
	Reason string
}

// RiggerStackCheckRequest is a check of at most riggerCheckMaxStacks stacks.
type RiggerStackCheckRequest struct {
	Stacks []RiggerStackCheck
	structs.QueryOptions
}

// RiggerStackCheckResponse are the answers, in the order of the stacks.
type RiggerStackCheckResponse struct {
	Results []RiggerStackCheckResult
	structs.QueryMeta
}

// StackCheck answers for each stack whether it changed since its last
// apply. A stack needs what its plan needs (read on the releases of its
// namespace); one the token may not plan is answered send without a
// reason, which tells nothing of it. Any server answers a stale read.
func (r *Rigger) StackCheck(args *RiggerStackCheckRequest, reply *RiggerStackCheckResponse) (retErr error) {
	defer r.srv.recoverRigger("Rigger.StackCheck", &retErr)

	authErr := r.srv.Authenticate(r.ctx, args)
	if done, err := r.srv.forward("Rigger.StackCheck", args, args, reply); done {
		return err
	}

	if authErr != nil {
		return structs.ErrPermissionDenied
	}

	if len(args.Stacks) > riggerCheckMaxStacks {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "%s", riggerCheckTooMany)
	}

	namespaces := make([]string, len(args.Stacks))

	for i, c := range args.Stacks {
		namespaces[i] = cmp.Or(c.Namespace, args.RequestNamespace())

		switch {
		case c.Stack == "":
			return structs.NewErrRPCCodedf(http.StatusBadRequest, "stack %d of the check has no name", i+1)
		case strings.Contains(namespaces[i], "*"):
			return structs.NewErrRPCCodedf(http.StatusBadRequest,
				"stack %d of the check names the namespace %q: a check names one namespace for each stack", i+1, namespaces[i])
		}
	}

	aclObj, err := r.srv.ResolveACL(args)
	if err != nil {
		return err
	}

	snap, err := r.srv.State().Snapshot()
	if err != nil {
		return err
	}

	evaluation, err := r.srv.riggerEvaluationDigest(snap)
	if err != nil {
		return err
	}

	reply.Results = make([]RiggerStackCheckResult, 0, len(args.Stacks))

	for i, c := range args.Stacks {
		namespace := namespaces[i]
		res := RiggerStackCheckResult{Namespace: namespace, Stack: c.Stack, Answer: api.RiggerCheckSend}

		if aclObj == nil || aclObj.AllowObjectOperation(namespace, structs.ReleaseKindRef, acl.ObjectCapabilityRead) {
			if res.Answer, res.Reason, err = checkRiggerStack(snap, aclObj, namespace, c, evaluation); err != nil {
				return err
			}
		}

		reply.Results = append(reply.Results, res)
	}

	index, err := snap.Index(state.TableRiggerStackRecords)
	if err != nil {
		return err
	}

	reply.Index = max(1, index)
	r.srv.setQueryMeta(&reply.QueryMeta)

	return nil
}

// checkRiggerStack compares a stack with its record: the answer and its
// reason, for a token of aclObj that may plan the stack.
func checkRiggerStack(snap *state.StateSnapshot, aclObj *acl.ACL, namespace string, c RiggerStackCheck,
	evaluation string) (string, string, error) {
	rec, err := snap.RiggerStackRecord(nil, namespace, c.Stack)
	if err != nil {
		return "", "", err
	}

	switch {
	case rec == nil:
		return api.RiggerCheckSend, api.RiggerCheckReasonNew, nil
	case !rec.Succeeded:
		// An apply that runs, failed, was cancelled, or did not do all it
		// planned: also one that skipped a release to remove because it ran
		// without prune. That is safe: an apply with prune afterwards
		// removes it, and records the stack.
		return api.RiggerCheckSend, api.RiggerCheckReasonFailed, nil
	case c.PackageDigest == "" || c.PackageDigest != rec.PackageDigest:
		// A published stack has no digest of a package: it is always sent.
		return api.RiggerCheckSend, api.RiggerCheckReasonPackage, nil
	case c.ValuesHash != rec.ValuesHash:
		return api.RiggerCheckSend, api.RiggerCheckReasonValues, nil
	case rec.EvaluationDigest != evaluation:
		return api.RiggerCheckSend, api.RiggerCheckReasonServers, nil
	}

	missing, err := riggerStackMissing(snap, aclObj, rec)
	if err != nil {
		return "", "", err
	}

	if missing {
		return api.RiggerCheckSend, api.RiggerCheckReasonMissing, nil
	}

	return api.RiggerCheckUnchanged, "", nil
}

// riggerStackMissing reports whether something an apply of the stack
// would put back is not as the record says: a release the stack owned is
// gone, is going (uninstalled), is owned by another stack or by none, or
// has another newest revision (a rollback, a write by another); a secret of
// the stack is gone or was written since (its modify index); a secret of
// its generated values is gone (an edit of it is no change: an apply writes
// only values missing, and one sent for an edit would not undo it).
//
// What the token may not read counts as there and unchanged, so that the
// answer tells nothing of it: a release in a namespace other than the
// stack's whose releases the token may not read, a secret it may not read.
// A release or secret of the stack changed out of band in such a namespace
// is therefore seen only by a token that may read there; the token that
// applies the stacks normally may, as the apply writes there.
func riggerStackMissing(snap *state.StateSnapshot, aclObj *acl.ACL, rec *structs.RiggerStackRecord) (bool, error) {
	owner := &structs.ReleaseOwner{Kind: structs.ReleaseOwnerKindStack, Namespace: rec.Namespace, Name: rec.Stack}

	for _, rel := range rec.Releases {
		if aclObj != nil && !aclObj.AllowObjectOperation(rel.Namespace, structs.ReleaseKindRef, acl.ObjectCapabilityRead) {
			continue
		}

		obj, err := snap.CustomObjectByName(nil, structs.ReleaseObjectGroup, structs.ReleaseKind, rel.Namespace, rel.Name)
		if err != nil {
			return false, err
		}

		if obj == nil || obj.Deleting() || obj.Status["phase"] == structs.ReleasePhaseUninstalling {
			return true, nil
		}

		// A release whose spec does not read is not as the apply left it.
		release, err := structs.ReleaseFromObject(obj)
		if err != nil || !release.Spec.Owner.Same(owner) || (rel.Revision != 0 && release.Spec.Revision != rel.Revision) {
			return true, nil //nolint:nilerr // answered missing: the apply writes it anew
		}
	}

	for _, sec := range rec.Secrets {
		if !aclObj.AllowSecretOperation(sec.Namespace, sec.Path, acl.NamespaceCapabilityReadSecret) {
			continue
		}

		now, err := snap.SecretByPath(nil, sec.Namespace, sec.Path)
		if err != nil {
			return false, err
		}

		if now == nil || now.Deleted || now.Destroyed || (!sec.Generated && now.ModifyIndex != sec.ModifyIndex) {
			return true, nil
		}
	}

	return false, nil
}

// riggerSecretIndexes sets the modify index of the secrets of a record that
// are not of its generated values to what the state snap has: those after
// the apply, which wrote them. A secret not there has none (0), which no
// secret has: the check finds it changed.
func riggerSecretIndexes(snap *state.StateSnapshot, rec *structs.RiggerStackRecord) error {
	for i, sec := range rec.Secrets {
		if sec.Generated {
			continue
		}

		now, err := snap.SecretByPath(nil, sec.Namespace, sec.Path)
		if err != nil {
			return err
		}

		rec.Secrets[i].ModifyIndex = 0
		if now != nil {
			rec.Secrets[i].ModifyIndex = now.ModifyIndex
		}
	}

	return nil
}

// riggerPlanSecrets are the secrets of the plan of a stack of a namespace:
// those it creates or overwrites, and those of its generated values.
func riggerPlanSecrets(namespace string, plan *rigger.StackPlan) []structs.RiggerStackSecret {
	var out []structs.RiggerStackSecret

	for _, sp := range plan.Secrets {
		out = append(out, structs.RiggerStackSecret{Namespace: cmp.Or(sp.Namespace, namespace), Path: sp.Path})
	}

	for _, ref := range plan.GeneratedSecrets() {
		out = append(out, structs.RiggerStackSecret{Namespace: cmp.Or(ref.Namespace, namespace), Path: ref.Path, Generated: true})
	}

	return out
}

// riggerEvaluation is what the servers add to the evaluation of a stack
// themselves, beyond its package and its values: the version of their
// Rigger, their region, and every setting of the servers the evaluation
// reads. Its digest is in the record of each apply; a stack whose record
// has another is sent again (api.RiggerCheckReasonServers).
//
// The admission policies are not part of it: they gate an apply, they do
// not change what a stack renders. A changed admission policy therefore
// does not make a stack be sent again. Nor is the commit of a registry's
// last sync (see riggerEvaluationRegistry).
type riggerEvaluation struct {
	// Version is the version of Norca and of the commit it was built from:
	// the library of Rigger is built with it.
	Version string
	Region  string
	// Limits are those of the evaluation (rigger.evaluation_max_steps),
	// Process those of the process it runs in, Fetch those of the fetcher
	// that reads the copies of the registries.
	Limits  rigger.Limits
	Process RiggerProcessLimits
	Fetch   fetch.Limits
	// Registries decide which sources of a package must be signed, and
	// by which keys (the PackageTrust of the sources of a request): by name.
	Registries []riggerEvaluationRegistry
}

// riggerEvaluationRegistry is what of a registry can change whether the
// servers take a package they took before, or what it renders. Nothing of a
// registry changes the render: a package brings its sources. Its type, its
// source and the source of its last good sync decide which repositories it
// covers, and its trusted keys which of their sources must be signed and by
// what keys (the sources of a git repository, gitPackageTrust); Synced, that
// the global registry has an index at all, without which every source of it
// is refused.
//
// The commit of the last sync is not part of it, so that a sync alone sends
// no stack again: the copy of a git registry (registryCopy) and the listing
// of the global registry only tell whether a source is of a registry and
// signed, the kind the admission policies read, and those are not part of
// the digest. A version the global registry lists differently or blocks
// after a sync (a blocked version, other keys of its namespace) is checked
// at the next apply of the stack that is sent for another reason. The
// credentials, the display and the times of the syncs change nothing.
type riggerEvaluationRegistry struct {
	Name         string
	Type         string
	Source       string
	TrustedKeys  []string
	SyncedSource string
	Synced       bool
}

// riggerEvaluationOf returns what the servers add to an evaluation as the
// state snap has it.
func (s *Server) riggerEvaluationOf(snap *state.StateSnapshot) (*riggerEvaluation, error) {
	v := norcaversion.GetVersion()

	ev := &riggerEvaluation{
		Version: strings.Join([]string{norcaversion.NorcaVersion, v.Version, v.VersionPrerelease, v.VersionMetadata, v.Revision}, "|"),
		Region:  s.Region(),
		Limits:  riggerLimits(s.config.RiggerEvaluationSteps),
		Process: riggerProcessDefaults(s.config.RiggerProcessLimits),
		Fetch:   riggerFetchLimits(s.config.RiggerFetchLimits),
	}

	iter, err := snap.CustomObjects(nil, structs.RiggerObjectGroup, structs.RiggerRegistryKind, "", state.SortDefault)
	if err != nil {
		return nil, err
	}

	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		obj, ok := raw.(*structs.CustomObject)
		if !ok {
			continue
		}

		reg, err := riggerRegistryFromObject(obj)
		if err != nil {
			return nil, err
		}

		ev.Registries = append(ev.Registries, riggerEvaluationRegistry{
			Name: reg.Name, Type: reg.Spec.Type, Source: reg.Spec.Source, TrustedKeys: slices.Sorted(slices.Values(reg.Spec.TrustedKeys)),
			SyncedSource: reg.Status.Source, Synced: reg.Status.Commit != "",
		})
	}

	slices.SortFunc(ev.Registries, func(a, b riggerEvaluationRegistry) int { return cmp.Compare(a.Name, b.Name) })

	return ev, nil
}

// digest is "sha256:" and the hexadecimal SHA-256 of the evaluation as JSON.
func (ev *riggerEvaluation) digest() (string, error) {
	data, err := json.Marshal(ev)
	if err != nil {
		return "", err
	}

	sum := sha256.Sum256(data)

	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// riggerEvaluationDigest is the digest of what the servers add to an
// evaluation now, as the state snap has it.
func (s *Server) riggerEvaluationDigest(snap *state.StateSnapshot) (string, error) {
	ev, err := s.riggerEvaluationOf(snap)
	if err != nil {
		return "", err
	}

	return ev.digest()
}

// riggerRecordChange is what a write of an operation does to the record of
// its stack: writes record, or with remove deletes the record of the stack
// record names. atEnd marks the change by the end of the operation, which
// leaves the record of a newer operation as it is
// (structs.RiggerOperationWriteRequest.RecordAtEnd).
type riggerRecordChange struct {
	record *structs.RiggerStackRecord
	remove bool
	atEnd  bool
}

// riggerRecordAtStart is the change of the record of a stack by an
// operation as it starts: an apply leaves a record that did not succeed, a
// destroy deletes the record.
func riggerRecordAtStart(op *RiggerOperation) *riggerRecordChange {
	rec := &structs.RiggerStackRecord{Namespace: op.Namespace, Stack: op.Spec.Stack, Operation: op.Name}

	return &riggerRecordChange{record: rec, remove: op.Spec.Action == riggerOperationDestroy}
}

// riggerRecordNotApplied is the change of the record of a stack by the end
// of an operation that is not an apply succeeded in full: as at its start,
// unless a newer operation of the stack wrote the record since.
func riggerRecordNotApplied(op *RiggerOperation) *riggerRecordChange {
	c := riggerRecordAtStart(op)
	c.atEnd = true

	return c
}

// riggerRecordAtEnd is the change of the record of a stack at the end of
// one of its operations, which ended in phase with the outcomes. applied is
// the record of the apply should it succeed in full (its digests). An apply
// succeeded in full when it ended Succeeded and every release of the stack
// was installed, upgraded or unchanged, none failed, skipped or stopped at
// an approval gate: then the record has the releases the stack owns with
// their revision, and the secrets of applied (riggerSecretIndexes sets
// their modify index).
func riggerRecordAtEnd(op *RiggerOperation, applied *structs.RiggerStackRecord, phase string,
	outcomes []RiggerOperationRelease) *riggerRecordChange {

	if op.Spec.Action != riggerOperationApply || phase != riggerOpSucceeded || applied == nil {
		return riggerRecordNotApplied(op)
	}

	rec := applied.Copy()
	rec.Namespace, rec.Stack, rec.Operation, rec.Succeeded = op.Namespace, op.Spec.Stack, op.Name, true
	rec.Releases = nil

	for _, o := range outcomes {
		if o.Failed || o.Skipped || o.Gate != "" {
			return riggerRecordNotApplied(op)
		}

		switch rigger.ReleaseAction(o.Action) {
		case rigger.ActionInstall, rigger.ActionUpgrade, rigger.ActionUnchanged:
			rec.Releases = append(rec.Releases, structs.RiggerStackRelease{Namespace: o.Namespace, Name: o.Release, Revision: o.Revision})
		case rigger.ActionRemove, rigger.ActionDisabled:
			// Pruned, or not installed by the stack: none of its own.
		default:
			return riggerRecordNotApplied(op)
		}
	}

	return &riggerRecordChange{record: rec, atEnd: true}
}
