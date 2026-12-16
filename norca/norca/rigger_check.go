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
	Reason    string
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

	for i, c := range args.Stacks {
		if c.Stack == "" {
			return structs.NewErrRPCCodedf(http.StatusBadRequest, "stack %d of the check has no name", i+1)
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

	for _, c := range args.Stacks {
		namespace := cmp.Or(c.Namespace, args.RequestNamespace())
		res := RiggerStackCheckResult{Namespace: namespace, Stack: c.Stack, Answer: api.RiggerCheckSend}

		if aclObj == nil || aclObj.AllowObjectOperation(namespace, structs.ReleaseKindRef, acl.ObjectCapabilityRead) {
			if res.Answer, res.Reason, err = checkRiggerStack(snap, namespace, c, evaluation); err != nil {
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
// reason.
func checkRiggerStack(snap *state.StateSnapshot, namespace string, c RiggerStackCheck, evaluation string) (string, string, error) {
	rec, err := snap.RiggerStackRecord(nil, namespace, c.Stack)
	if err != nil {
		return "", "", err
	}

	switch {
	case rec == nil:
		return api.RiggerCheckSend, api.RiggerCheckReasonNew, nil
	case !rec.Succeeded:
		return api.RiggerCheckSend, api.RiggerCheckReasonFailed, nil
	case c.PackageDigest == "" || c.PackageDigest != rec.PackageDigest:
		// A published stack has no digest of a package: it is always sent.
		return api.RiggerCheckSend, api.RiggerCheckReasonPackage, nil
	case c.ValuesHash != rec.ValuesHash:
		return api.RiggerCheckSend, api.RiggerCheckReasonValues, nil
	case rec.EvaluationDigest != evaluation:
		return api.RiggerCheckSend, api.RiggerCheckReasonServers, nil
	}

	missing, err := riggerStackMissing(snap, rec)
	if err != nil {
		return "", "", err
	}

	if missing {
		return api.RiggerCheckSend, api.RiggerCheckReasonMissing, nil
	}

	return api.RiggerCheckUnchanged, "", nil
}

// riggerStackMissing reports whether a release the record says the stack
// owned is gone, is going (uninstalled), or is owned by another stack or by
// none.
func riggerStackMissing(snap *state.StateSnapshot, rec *structs.RiggerStackRecord) (bool, error) {
	owner := &structs.ReleaseOwner{Kind: structs.ReleaseOwnerKindStack, Namespace: rec.Namespace, Name: rec.Stack}

	for _, rel := range rec.Releases {
		obj, err := snap.CustomObjectByName(nil, structs.ReleaseObjectGroup, structs.ReleaseKind, rel.Namespace, rel.Name)
		if err != nil {
			return false, err
		}

		if obj == nil || obj.Deleting() || obj.Status["phase"] == structs.ReleasePhaseUninstalling {
			return true, nil
		}

		if !riggerReleaseOwner(obj).Same(owner) {
			return true, nil
		}
	}

	return false, nil
}

// riggerReleaseOwner is the owner of a release object (its spec.owner),
// nil for none or one that does not read.
func riggerReleaseOwner(obj *structs.CustomObject) *structs.ReleaseOwner {
	raw, ok := obj.Spec["owner"]
	if !ok || raw == nil {
		return nil
	}

	data, err := json.Marshal(raw)
	if err != nil {
		return nil
	}

	var owner structs.ReleaseOwner
	if err := json.Unmarshal(data, &owner); err != nil {
		return nil
	}

	return &owner
}

// riggerEvaluation is what the servers add to the evaluation of a stack
// themselves, beyond its package and its values: the version of their
// Rigger, their region, and every setting of the servers the evaluation
// reads. Its digest is in the record of each apply; a stack whose record
// has another is sent again (api.RiggerCheckReasonServers).
//
// The admission policies are not part of it: they gate an apply, they do
// not change what a stack renders. A changed admission policy therefore
// does not make a stack be sent again.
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
	// Registries decide which sources of a package are of a registry and
	// signed (the PackageTrust of the sources of a request): by name.
	Registries []riggerEvaluationRegistry
}

// riggerEvaluationRegistry is what the evaluation reads of a registry: its
// type and source, the keys its versions are signed with, and the source
// and commit of its last good sync (the listing of the global registry, the
// copies of a git registry). Its other fields (the credentials, the display,
// the times of the syncs) change nothing of a stack.
type riggerEvaluationRegistry struct {
	Name         string
	Type         string
	Source       string
	TrustedKeys  []string
	SyncedSource string
	Commit       string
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
			SyncedSource: reg.Status.Source, Commit: reg.Status.Commit,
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
// record names.
type riggerRecordChange struct {
	record *structs.RiggerStackRecord
	remove bool
}

// riggerRecordNotApplied is the change of the record of a stack by an
// operation that is not (yet) an apply succeeded in full, as when it
// starts: an apply leaves a record that did not succeed, a destroy deletes
// the record.
func riggerRecordNotApplied(op *RiggerOperation) *riggerRecordChange {
	rec := &structs.RiggerStackRecord{Namespace: op.Namespace, Stack: op.Spec.Stack, Operation: op.Name}

	return &riggerRecordChange{record: rec, remove: op.Spec.Action == riggerOperationDestroy}
}

// riggerRecordAtEnd is the change of the record of a stack at the end of
// one of its operations, which ended in phase with the outcomes. applied is
// the record of the apply should it succeed in full (its digests). An apply
// succeeded in full when it ended Succeeded and every release of the stack
// was installed, upgraded or unchanged, none failed, skipped or stopped at
// an approval gate: then the record has the releases the stack owns.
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
			rec.Releases = append(rec.Releases, structs.RiggerStackRelease{Namespace: o.Namespace, Name: o.Release})
		case rigger.ActionRemove, rigger.ActionDisabled:
			// Pruned, or not installed by the stack: none of its own.
		default:
			return riggerRecordNotApplied(op)
		}
	}

	return &riggerRecordChange{record: rec}
}
