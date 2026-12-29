// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/rigger"
	"github.com/hashicorp/go-memdb"
	metrics "github.com/hashicorp/go-metrics"
)

// Release endpoint installs, upgrades, rolls back, tests and uninstalls pack
// releases, and reads them. Applying a release grants no permissions: every
// resource is written with the token of the caller through the endpoint of
// its type. The release objects themselves are authorized with the object
// rules of the rigger.norca.io/Release kind.
type Release struct {
	srv *Server
	ctx *RPCContext
}

func NewReleaseEndpoint(srv *Server, ctx *RPCContext) *Release {
	return &Release{srv: srv, ctx: ctx}
}

// authorize resolves the ACL of a request and checks an object capability
// on releases in the namespace.
func (r *Release) authorize(args structs.RequestWithIdentity, namespace, capability string) (*acl.ACL, error) {
	aclObj, err := r.srv.ResolveACL(args)
	if err != nil {
		return nil, err
	}
	if namespace == structs.AllNamespacesSentinel {
		if !aclObj.AllowObjectOperationInAnyNamespace(structs.ReleaseKindRef, capability) {
			return nil, structs.ErrPermissionDenied
		}
		return aclObj, nil
	}
	if !aclObj.AllowObjectOperation(namespace, structs.ReleaseKindRef, capability) {
		return nil, structs.ErrPermissionDenied
	}
	return aclObj, nil
}

// prepareWrite runs the checks common to the operations that change a
// release.
func (r *Release) prepareWrite(name string, dryRun bool) error {
	if err := structs.ValidateReleaseName(name); err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
	}
	// A dry run writes nothing, so it registers no kinds either. It needs none:
	// the releases are read from the state without them.
	if dryRun {
		return nil
	}
	if !ServersMeetMinimumNorcaVersion(r.srv.serf.Members(), r.srv.Region(), false) {
		return fmt.Errorf("all servers must be running Norca %v or later to use releases", minNorcaFeaturesVersion)
	}
	return r.srv.releases.ensureKinds()
}

func validateTimeout(d time.Duration) error {
	if d < 0 || d > structs.MaxReleaseTimeout {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "timeout must be between 0 and %s", structs.MaxReleaseTimeout)
	}
	return nil
}

// Apply installs or upgrades a release in the region of the request, or
// plans it with DryRun. What the caller says about who rendered the pack
// (Pack.ServerRendered) is dropped: the release counts as rendered by the
// client.
func (r *Release) Apply(args *structs.ReleaseApplyRequest, reply *structs.ReleaseApplyResponse) error {
	return r.applyInternal(args, reply, false, nil, "Release.Apply")
}

// applyInternal applies a release. forwardMethod is the RPC the request is
// forwarded with to the leader of its region ("" when the caller is the
// leader already). serverRendered marks the release as evaluated by the
// servers (release.pack.serverRendered): from a package they checked, or a
// stack or module they fetched by its name. It says who evaluated it, not
// where its content came from. Only a server that evaluated it itself
// (riggerServerEngine) sets it, with a call that is never forwarded.
// sources are the sources of the stack or module it was evaluated of, as
// the server checked them (release.sources), stored in the revision; nil
// for a release no server evaluated.
func (r *Release) applyInternal(args *structs.ReleaseApplyRequest, reply *structs.ReleaseApplyResponse,
	serverRendered bool, sources []rigger.CheckedSource, forwardMethod string) error {

	authErr := r.srv.Authenticate(r.ctx, args)
	if forwardMethod != "" {
		if done, err := r.srv.forward(forwardMethod, args, args, reply); done {
			return err
		}
	}
	r.srv.MeasureRPCRate("release", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "release", "apply"}, time.Now())

	// A dry run writes nothing and compares only what the caller may read
	// (releaseOp.plan), so reading releases is enough for it: a plan in a
	// pull request or of a GitOps binding that only plans needs no token
	// that could apply (gitops-rigger-design.md 6.7).
	namespace := args.RequestNamespace()
	capability := acl.ObjectCapabilityWrite
	if args.DryRun {
		capability = acl.ObjectCapabilityRead
	}
	if _, err := r.authorize(args, namespace, capability); err != nil {
		return err
	}
	if err := r.prepareWrite(args.Name, args.DryRun); err != nil {
		return err
	}
	if err := validateTimeout(args.Timeout); err != nil {
		return err
	}
	if args.MaxHistory < 0 {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "max_history can't be negative")
	}
	if args.DryRun && args.RecordOnly {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "dry_run and record_only are exclusive")
	}
	if err := args.Owner.Validate(); err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
	}
	if err := validateReleaseManager(args.Pack); err != nil {
		return err
	}
	if err := validateReleaseVariables(args.VariablesSchemas, args.VariableValues); err != nil {
		return err
	}
	resolveSecretNamespaces(args.Secrets, args.Resources, namespace)
	secrets, err := secretsByPath(args.Secrets, namespace)
	if err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
	}
	if err := checkSecretsHaveVariables(secrets, args.Resources, namespace); err != nil {
		return err
	}
	writeOnly, err := writeOnlySecretsOf(args, namespace)
	if err != nil {
		return err
	}

	op, cancel, err := r.srv.releases.newOp(args, args.AuthToken, namespace, args.Name, args.Timeout)
	if err != nil {
		return err
	}
	defer cancel()
	op.purgeSecrets = args.PurgeSecrets
	in := &applyInput{
		pack:           args.Pack,
		description:    args.Description,
		values:         args.Values,
		valuesHash:     args.ValuesHash,
		resources:      args.Resources,
		secrets:        secrets,
		writeOnly:      writeOnly,
		atomic:         args.Atomic,
		wait:           args.Wait,
		timeout:        args.Timeout,
		takeOwnership:  args.TakeOwnership,
		maxHistory:     args.MaxHistory,
		dryRun:         args.DryRun,
		recordOnly:     args.RecordOnly,
		serverRendered: serverRendered,
		sources:        releaseSources(sources),

		variablesSchemas: args.VariablesSchemas,

		owner:       args.Owner.Copy(),
		inputDigest: args.InputDigest,
		adopt:       args.Adopt,
	}
	if in.pack != nil {
		p := *in.pack
		p.TrustedSigner = ""
		p.ServerRendered = serverRendered
		in.pack = &p
	}
	if err := r.srv.releases.runApply(op, in, reply); err != nil {
		return err
	}
	reply.Index = max(1, r.srv.raft.AppliedIndex())
	return nil
}

// releaseSources are the sources a server checked as a revision stores
// them; nil for nil, none of a release no server evaluated.
func releaseSources(sources []rigger.CheckedSource) []*structs.ReleaseSource {
	if sources == nil {
		return nil
	}

	out := make([]*structs.ReleaseSource, 0, len(sources))
	for _, s := range sources {
		out = append(out, &structs.ReleaseSource{Kind: s.Kind, Source: s.Source, Version: s.Version, Signed: s.Signed})
	}
	return out
}

// resolveSecretNamespaces fills in the namespace of secrets given by path
// only: the namespace of the Variable of the pack with that path, if there
// is exactly one, or else the namespace of the release.
func resolveSecretNamespaces(secrets []*structs.ReleaseVariableSecret, resources []*structs.ReleaseResource, namespace string) {
	for _, s := range secrets {
		if s == nil || s.Namespace != "" {
			continue
		}
		var found []string
		for _, res := range resources {
			if res != nil && res.Type == structs.ReleaseResourceVariable && res.Variable != nil && res.Variable.Path == s.Path {
				ns := res.Variable.Namespace
				if ns == "" {
					ns = namespace
				}
				found = append(found, ns)
			}
		}
		if len(found) == 1 {
			s.Namespace = found[0]
		}
	}
}

// checkSecretsHaveVariables rejects secrets for Variables that are not
// resources of the release.
func checkSecretsHaveVariables(secrets map[string]map[string]string, resources []*structs.ReleaseResource, namespace string) error {
	for key := range secrets {
		found := false
		for _, res := range resources {
			if res == nil || res.Type != structs.ReleaseResourceVariable || res.Variable == nil {
				continue
			}
			ns := res.Variable.Namespace
			if ns == "" {
				ns = namespace
			}
			if ns+"/"+res.Variable.Path == key {
				found = true
				break
			}
		}
		if !found {
			return structs.NewErrRPCCodedf(http.StatusBadRequest, "secret items for %q, which is not a variable of the module", key)
		}
	}
	return nil
}

// Rollback applies the resources of an earlier revision as a new revision.
func (r *Release) Rollback(args *structs.ReleaseRollbackRequest, reply *structs.ReleaseApplyResponse) error {
	authErr := r.srv.Authenticate(r.ctx, args)
	if done, err := r.srv.forward("Release.Rollback", args, args, reply); done {
		return err
	}
	r.srv.MeasureRPCRate("release", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "release", "rollback"}, time.Now())

	namespace := args.RequestNamespace()
	if _, err := r.authorize(args, namespace, acl.ObjectCapabilityWrite); err != nil {
		return err
	}
	if err := r.prepareWrite(args.Name, args.DryRun); err != nil {
		return err
	}
	if err := validateTimeout(args.Timeout); err != nil {
		return err
	}

	snap, err := r.srv.State().Snapshot()
	if err != nil {
		return err
	}
	_, rel, err := releaseObject(snap, namespace, args.Name)
	if err != nil {
		return err
	}
	if rel == nil {
		return structs.NewErrRPCCodedf(http.StatusNotFound, "release %q not found", args.Name)
	}
	target := args.Revision
	if target == 0 {
		revs, err := releaseRevisions(snap, namespace, args.Name)
		if err != nil {
			return err
		}
		for i := len(revs) - 1; i >= 0; i-- {
			rev := revs[i]
			if rev.Revision < rel.Status.Revision &&
				(rev.Status.Phase == structs.ReleasePhaseDeployed || rev.Status.Phase == structs.ReleasePhaseSuperseded) {
				target = rev.Revision
				break
			}
		}
		if target == 0 {
			return structs.NewErrRPCCodedf(http.StatusBadRequest, "release %q has no earlier revision to roll back to", args.Name)
		}
	}
	rev, _, err := releaseRevision(snap, namespace, args.Name, target)
	if err != nil {
		return err
	}
	if rev == nil {
		return structs.NewErrRPCCodedf(http.StatusNotFound, "revision %d of release %q not found (it may have been pruned)", target, args.Name)
	}

	op, cancel, err := r.srv.releases.newOp(args, args.AuthToken, namespace, args.Name, args.Timeout)
	if err != nil {
		return err
	}
	defer cancel()
	in := &applyInput{
		action:      structs.ReleaseActionRollback,
		rollbackOf:  target,
		pack:        rev.Spec.Pack,
		description: fmt.Sprintf("Rollback to revision %d", target),
		values:      rev.Spec.Values,
		valuesHash:  rev.Spec.ValuesHash,
		resources:   rev.Resources,
		atomic:      args.Atomic,
		wait:        args.Wait,
		timeout:     args.Timeout,
		dryRun:      args.DryRun,

		variablesSchemas: rev.Spec.VariablesSchemas,

		owner:       rev.Spec.Owner.Copy(),
		inputDigest: rev.Spec.InputDigest,
		adopt:       args.Adopt,
	}
	if in.pack != nil {
		p := *in.pack
		p.TrustedSigner = ""
		in.pack = &p
		// The resources of the revision are those the server rendered
		// then, of the sources it checked then; the revisions are written
		// by the servers only.
		in.serverRendered = p.ServerRendered
		// A revision without sources presents none, as a direct apply: a
		// rule on release.sources fails for it rather than holding for an
		// empty list.
		if p.ServerRendered && rev.Spec.Sources != nil {
			in.sources = append([]*structs.ReleaseSource{}, rev.Spec.Sources...)
		}
	}
	if err := r.srv.releases.runApply(op, in, reply); err != nil {
		return err
	}
	reply.Index = max(1, r.srv.raft.AppliedIndex())
	return nil
}

// Delete uninstalls a release: its pre-delete hooks run, its resources are
// deleted in reverse order (unless they are orphaned), its post-delete hooks
// run, and the release and its revisions are deleted.
func (r *Release) Delete(args *structs.ReleaseDeleteRequest, reply *structs.ReleaseDeleteResponse) error {
	authErr := r.srv.Authenticate(r.ctx, args)
	if done, err := r.srv.forward("Release.Delete", args, args, reply); done {
		return err
	}
	r.srv.MeasureRPCRate("release", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "release", "delete"}, time.Now())

	// A dry run writes nothing, so reading releases is enough, as for one of
	// Apply.
	namespace := args.RequestNamespace()
	capability := acl.ObjectCapabilityWrite
	if args.DryRun {
		capability = acl.ObjectCapabilityRead
	}
	if _, err := r.authorize(args, namespace, capability); err != nil {
		return err
	}
	if err := r.prepareWrite(args.Name, args.DryRun); err != nil {
		return err
	}
	if err := validateTimeout(args.Timeout); err != nil {
		return err
	}
	switch args.Propagation {
	case "", structs.ReleasePropagationBackground, structs.ReleasePropagationOrphan:
	default:
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "invalid propagation %q, must be %q or %q",
			args.Propagation, structs.ReleasePropagationBackground, structs.ReleasePropagationOrphan)
	}
	orphan := args.Propagation == structs.ReleasePropagationOrphan

	m := r.srv.releases
	if !args.DryRun {
		release, err := m.acquire(namespace, args.Name)
		if err != nil {
			return err
		}
		defer release()
	}

	snap, err := r.srv.State().Snapshot()
	if err != nil {
		return err
	}
	obj, rel, err := releaseObject(snap, namespace, args.Name)
	if err != nil {
		return err
	}
	if rel == nil {
		return structs.NewErrRPCCodedf(http.StatusNotFound, "release %q not found", args.Name)
	}
	// A revision that can't be read must not keep the release for ever: its
	// resources are deleted by the list in the status of the release.
	var resources []*structs.ReleaseResource
	var unreadable error
	if rel.Status.Revision > 0 {
		rev, _, err := releaseRevision(snap, namespace, args.Name, rel.Status.Revision)
		if errors.Is(err, structs.ErrReleaseRevisionContent) {
			unreadable = err
		} else if err != nil {
			return err
		}
		if rev != nil {
			resources = rev.Resources
		}
	}

	op, cancel, err := m.newOp(args, args.AuthToken, namespace, args.Name, args.Timeout)
	if err != nil {
		return err
	}
	defer cancel()
	op.purgeSecrets = args.PurgeSecrets
	aclObj, err := op.resolveACL()
	if err != nil {
		return err
	}
	var refs []*structs.ReleaseResourceRef
	if !orphan {
		for _, ref := range rel.Status.Resources {
			if ref != nil {
				refs = append(refs, ref)
			}
		}
		sortRefsForDeletion(refs)
	}
	if args.DryRun {
		if reply.Changes, err = op.planDeletions(snap, aclObj, structs.ReleaseActionUninstall, refs); err != nil {
			return err
		}
		reply.Release = rel
		return nil
	}
	if err := op.checkPurge(snap, aclObj, structs.ReleaseActionUninstall, refs); err != nil {
		return err
	}
	// The uninstall claims each resource right before it deletes it
	// (stillReleases), so that no other release operation or tenant pass
	// writes it meanwhile.
	op.claim = m.claims.claimant(claimRelease, namespace+"/"+args.Name)
	defer m.claims.release(op.claim)
	rel.Status.Phase = structs.ReleasePhaseUninstalling
	rel.Status.LastOperation = &structs.ReleaseOperation{
		ID: op.id, Action: structs.ReleaseActionUninstall, Revision: rel.Status.Revision, User: op.user, StartTime: nowRFC3339(),
		PurgeSecrets: op.purgeSecrets,
	}
	if op.leadershipEnded() {
		return op.interruptedError()
	}
	if rel, err = m.writeRelease(rel, obj.ModifyIndex); err != nil {
		return err
	}
	op.fence = newReleaseFence(rel)

	// An uninstall that a leader change interrupted records nothing
	// (release_leader.go).
	fail := func(cause error) error {
		if op.interrupted() {
			return op.interruptedError()
		}
		rel.Status.Phase = structs.ReleasePhaseFailed
		rel.Status.Resources = op.withoutDisowned(rel.Status.Resources)
		rel.Status.LastOperation.Error = cause.Error()
		rel.Status.LastOperation.EndTime = nowRFC3339()
		rel.Status.LastOperation.Warnings = op.warnings
		if _, err := op.writeLatestRelease(rel); errors.Is(err, errReleaseInterrupted) {
			return op.interruptedError()
		} else if err != nil {
			m.logger.Warn("failed to record failed uninstall", "release", rel.Name, "error", err)
		}
		return fmt.Errorf("uninstalling release %q failed: %w", rel.Name, cause)
	}

	runHooks := !args.NoHooks && !orphan
	if runHooks && unreadable != nil {
		op.warn("the hooks of revision %d don't run, it can't be read: %v", rel.Status.Revision, unreadable)
	}
	if runHooks {
		if err := op.runHooks(resources, structs.ReleaseHookPreDelete); err != nil {
			return fail(err)
		}
	}
	if !orphan {
		// Hook jobs kept by their deletion policy go with the release: those
		// of every kept revision. Hook jobs are not among the resources of
		// the release, so nothing reserves their IDs: only a live job that
		// carries the marks of this release is one of its hooks.
		hookRefs, err := op.hookRefs(snap)
		if err != nil {
			return fail(err)
		}
		store := r.srv.State()
		for _, ref := range hookRefs {
			job, err := store.JobByID(nil, ref.Namespace, ref.Name)
			if err != nil {
				return fail(err)
			}
			if jobOfRelease(job, namespace, args.Name) {
				refs = append(refs, ref)
			}
		}
		sortRefsForDeletion(refs)
		if err := op.deleteResources(refs, false); err != nil {
			return fail(err)
		}
	} else {
		op.orphanObjects(rel)
	}
	if runHooks {
		if err := op.runHooks(resources, structs.ReleaseHookPostDelete); err != nil {
			return fail(err)
		}
	}

	// Delete the revisions, then the release, each while the operation is
	// not interrupted and with check-and-set on what it read (ATM-16).
	snap, err = r.srv.State().Snapshot()
	if err != nil {
		return err
	}
	revs, err := releaseRevisions(snap, namespace, args.Name)
	if err != nil {
		return err
	}
	for _, rev := range revs {
		if err := op.deleteRevision(rev); err != nil {
			return fail(err)
		}
	}
	if err := op.deleteRelease(); err != nil {
		return op.answer(err)
	}

	// The answer says what the uninstall left (op.disown): the release
	// object with its warnings is gone.
	rel.Status.LastOperation.EndTime = nowRFC3339()
	rel.Status.LastOperation.Warnings = op.warnings
	reply.Release = rel
	reply.Changes = op.changes
	reply.Index = max(1, r.srv.raft.AppliedIndex())
	return nil
}

// hookRefs returns the hook jobs of all kept revisions of the release. It warns
// of a revision that can't be read.
func (op *releaseOp) hookRefs(snap *state.StateSnapshot) ([]*structs.ReleaseResourceRef, error) {
	revs, err := releaseRevisions(snap, op.namespace, op.name)
	if err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	var out []*structs.ReleaseResourceRef
	for _, rev := range revs {
		resources, err := structs.DecodeReleaseResources(rev.Spec.Content)
		if err != nil {
			op.warn("the hook jobs of revision %d may be left, it can't be read: %v", rev.Revision, err)
			continue
		}
		for _, res := range resources {
			if !res.IsHook() {
				continue
			}
			ref := res.Ref()
			ref.Hook = ""
			if _, ok := seen[ref.Key()]; !ok {
				seen[ref.Key()] = struct{}{}
				out = append(out, ref)
			}
		}
	}
	return out, nil
}

// orphanObjects removes the owner references to the release from the
// objects it owns, so that they outlive it.
func (op *releaseOp) orphanObjects(rel *structs.Release) {
	snap, err := op.m.srv.State().Snapshot()
	if err != nil {
		return
	}
	for _, ref := range rel.Status.Resources {
		if ref == nil || ref.Type != structs.ReleaseResourceObject {
			continue
		}
		live, err := op.m.readLive(snap, ref)
		if err != nil || !live.exists() {
			continue
		}
		obj := live.res.Object
		var owners []*structs.ObjectOwnerReference
		for _, o := range obj.Owners {
			if o != nil && !(o.Kind == structs.ReleaseKindRef && o.Namespace == rel.Namespace && o.Name == rel.Name) {
				owners = append(owners, o)
			}
		}
		if len(owners) == len(obj.Owners) {
			continue
		}
		obj.Owners = owners
		if _, err := op.applyResource(live.res); err != nil {
			op.warn("failed to orphan %s: %v", ref, err)
		}
	}
}

// Test runs the test hooks of the deployed revision of a release and
// records the result in its status.
func (r *Release) Test(args *structs.ReleaseTestRequest, reply *structs.ReleaseTestResponse) error {
	authErr := r.srv.Authenticate(r.ctx, args)
	if done, err := r.srv.forward("Release.Test", args, args, reply); done {
		return err
	}
	r.srv.MeasureRPCRate("release", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "release", "test"}, time.Now())

	namespace := args.RequestNamespace()
	if _, err := r.authorize(args, namespace, acl.ObjectCapabilityWrite); err != nil {
		return err
	}
	if err := r.prepareWrite(args.Name, false); err != nil {
		return err
	}
	if err := validateTimeout(args.Timeout); err != nil {
		return err
	}

	m := r.srv.releases
	release, err := m.acquire(namespace, args.Name)
	if err != nil {
		return err
	}
	defer release()

	snap, err := r.srv.State().Snapshot()
	if err != nil {
		return err
	}
	_, rel, err := releaseObject(snap, namespace, args.Name)
	if err != nil {
		return err
	}
	if rel == nil {
		return structs.NewErrRPCCodedf(http.StatusNotFound, "release %q not found", args.Name)
	}
	if rel.Status.Revision == 0 {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "release %q has no deployed revision", args.Name)
	}
	rev, _, err := releaseRevision(snap, namespace, args.Name, rel.Status.Revision)
	if err != nil {
		return err
	}
	if rev == nil {
		return structs.NewErrRPCCodedf(http.StatusNotFound, "revision %d of release %q not found", rel.Status.Revision, args.Name)
	}

	op, cancel, err := m.newOp(args, args.AuthToken, namespace, args.Name, args.Timeout)
	if err != nil {
		return err
	}
	defer cancel()
	// The test runs while the release stays as it was read: a leader change
	// that marked it failed, or an operation started on a new leader, stops
	// it (release_leader.go).
	op.fence = newReleaseFence(rel)
	result := &structs.ReleaseTestResult{Revision: rev.Revision, StartTime: nowRFC3339()}
	testErr := op.runHooks(rev.Resources, structs.ReleaseHookTest)
	if op.interrupted() {
		return op.testInterruptedError()
	}
	result.EndTime = nowRFC3339()
	result.Hooks = op.hooks
	result.Succeeded = testErr == nil

	rel.Status.LastTest = result
	evType, reason := structs.ObjectEventTypeNormal, "TestSucceeded"
	msg := fmt.Sprintf("%d test hooks of revision %d succeeded", len(result.Hooks), rev.Revision)
	if testErr != nil {
		evType, reason, msg = structs.ObjectEventTypeWarning, "TestFailed", testErr.Error()
	}
	if _, err := op.writeLatestRelease(rel); errors.Is(err, errReleaseInterrupted) {
		return op.testInterruptedError()
	} else if err != nil {
		return err
	}
	m.recordEvent(namespace, args.Name, evType, reason, msg, nil)
	reply.Result = result
	reply.Index = max(1, r.srv.raft.AppliedIndex())
	return nil
}

// Drift checks a release for drift now and updates its Drifted condition.
func (r *Release) Drift(args *structs.ReleaseDriftRequest, reply *structs.ReleaseDriftResponse) error {
	authErr := r.srv.Authenticate(r.ctx, args)
	if done, err := r.srv.forward("Release.Drift", args, args, reply); done {
		return err
	}
	r.srv.MeasureRPCRate("release", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "release", "drift"}, time.Now())

	namespace := args.RequestNamespace()
	if _, err := r.authorize(args, namespace, acl.ObjectCapabilityRead); err != nil {
		return err
	}
	if err := structs.ValidateReleaseName(args.Name); err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
	}

	rel, entries, err := r.srv.releases.checkDrift(namespace, args.Name)
	if err != nil {
		return err
	}
	if rel == nil {
		return structs.NewErrRPCCodedf(http.StatusNotFound, "release %q not found", args.Name)
	}
	reply.Drifted = len(entries) > 0
	reply.Revision = rel.Status.Revision
	reply.Resources = entries
	reply.Index = max(1, r.srv.raft.AppliedIndex())
	return nil
}

// List lists the releases of a namespace, or of all namespaces with "*".
func (r *Release) List(args *structs.ReleaseListRequest, reply *structs.ReleaseListResponse) error {
	authErr := r.srv.Authenticate(r.ctx, args)
	if done, err := r.srv.forward("Release.List", args, args, reply); done {
		return err
	}
	r.srv.MeasureRPCRate("release", structs.RateMetricList, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "release", "list"}, time.Now())

	namespace := args.RequestNamespace()
	aclObj, err := r.authorize(args, namespace, acl.ObjectCapabilityRead)
	if err != nil {
		return err
	}

	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, store *state.StateStore) error {
			iter, err := store.CustomObjects(ws, structs.ReleaseObjectGroup, structs.ReleaseKind, namespace, state.SortDefault)
			if err != nil {
				return err
			}
			releases := []*structs.Release{}
			for raw := iter.Next(); raw != nil; raw = iter.Next() {
				obj := raw.(*structs.CustomObject)
				if namespace != structs.AllNamespacesSentinel && obj.Namespace != namespace {
					continue
				}
				if !aclObj.AllowObjectOperation(obj.Namespace, structs.ReleaseKindRef, acl.ObjectCapabilityRead) {
					continue
				}
				if args.Prefix != "" && !hasPrefix(obj.Name, args.Prefix) {
					continue
				}
				rel, err := structs.ReleaseFromObject(obj)
				if err != nil {
					return err
				}
				if args.Owner != "" && (rel.Spec == nil || rel.Spec.Owner.String() != args.Owner) {
					continue
				}
				releases = append(releases, rel)
			}
			reply.Releases = releases
			index, err := store.Index(state.TableCustomObjects)
			if err != nil {
				return err
			}
			reply.Index = max(1, index)
			r.srv.setQueryMeta(&reply.QueryMeta)
			return nil
		}}
	return r.srv.blockingRPC(&opts)
}

func hasPrefix(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}

// GetRelease returns a release, or nil if it doesn't exist.
func (r *Release) GetRelease(args *structs.ReleaseSpecificRequest, reply *structs.SingleReleaseResponse) error {
	authErr := r.srv.Authenticate(r.ctx, args)
	if done, err := r.srv.forward("Release.GetRelease", args, args, reply); done {
		return err
	}
	r.srv.MeasureRPCRate("release", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "release", "get_release"}, time.Now())

	namespace := args.RequestNamespace()
	if _, err := r.authorize(args, namespace, acl.ObjectCapabilityRead); err != nil {
		return err
	}

	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, store *state.StateStore) error {
			obj, err := store.CustomObjectByName(ws, structs.ReleaseObjectGroup, structs.ReleaseKind, namespace, args.Name)
			if err != nil {
				return err
			}
			reply.Release = nil
			if obj != nil {
				if reply.Release, err = structs.ReleaseFromObject(obj); err != nil {
					return err
				}
				// The Ready condition of an operation that ended at an
				// approval gate follows the deployments (Norca); the
				// drift check records it. A blocking read returns when
				// one of the release's jobs, their deployments or
				// evaluations changes it (review finding M6, re-review
				// finding N7).
				_, index, err := refreshReleaseReady(ws, store, reply.Release, time.Now())
				if err != nil {
					return err
				}
				reply.Index = max(obj.ModifyIndex, index)
			} else {
				index, err := store.Index(state.TableCustomObjects)
				if err != nil {
					return err
				}
				reply.Index = max(1, index)
			}
			r.srv.setQueryMeta(&reply.QueryMeta)
			return nil
		}}
	return r.srv.blockingRPC(&opts)
}

// History lists the revisions of a release, newest first, without their
// content.
func (r *Release) History(args *structs.ReleaseSpecificRequest, reply *structs.ReleaseHistoryResponse) error {
	authErr := r.srv.Authenticate(r.ctx, args)
	if done, err := r.srv.forward("Release.History", args, args, reply); done {
		return err
	}
	r.srv.MeasureRPCRate("release", structs.RateMetricList, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "release", "history"}, time.Now())

	namespace := args.RequestNamespace()
	if _, err := r.authorize(args, namespace, acl.ObjectCapabilityRead); err != nil {
		return err
	}

	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, store *state.StateStore) error {
			iter, err := store.CustomObjectsByLabel(ws, structs.ReleaseLabel, args.Name, state.SortDefault)
			if err != nil {
				return err
			}
			var revs []*structs.ReleaseRevision
			for raw := iter.Next(); raw != nil; raw = iter.Next() {
				obj := raw.(*structs.CustomObject)
				if obj.Group != structs.ReleaseObjectGroup || obj.Kind != structs.ReleaseRevisionKind || obj.Namespace != namespace {
					continue
				}
				rev, err := structs.ReleaseRevisionFromObject(obj)
				if err != nil {
					return err
				}
				revs = append(revs, rev.WithoutContent())
			}
			sortRevisions(revs)
			out := make([]*structs.ReleaseRevision, 0, len(revs))
			for i := len(revs) - 1; i >= 0; i-- {
				out = append(out, revs[i])
			}
			reply.Revisions = out
			index, err := store.Index(state.TableCustomObjects)
			if err != nil {
				return err
			}
			reply.Index = max(1, index)
			r.srv.setQueryMeta(&reply.QueryMeta)
			return nil
		}}
	return r.srv.blockingRPC(&opts)
}

// GetRevision returns a revision with its resources. As the resources
// contain the full job specifications, it also requires the read-job
// capability in the namespace of the release.
func (r *Release) GetRevision(args *structs.ReleaseRevisionRequest, reply *structs.SingleReleaseRevisionResponse) error {
	authErr := r.srv.Authenticate(r.ctx, args)
	if done, err := r.srv.forward("Release.GetRevision", args, args, reply); done {
		return err
	}
	r.srv.MeasureRPCRate("release", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "release", "get_revision"}, time.Now())

	namespace := args.RequestNamespace()
	aclObj, err := r.authorize(args, namespace, acl.ObjectCapabilityRead)
	if err != nil {
		return err
	}
	if !aclObj.AllowNsOp(namespace, acl.NamespaceCapabilityReadJob) {
		return structs.ErrPermissionDenied
	}

	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, store *state.StateStore) error {
			obj, err := store.CustomObjectByName(ws, structs.ReleaseObjectGroup, structs.ReleaseRevisionKind,
				namespace, structs.ReleaseRevisionObjectName(args.Name, args.Revision))
			if err != nil {
				return err
			}
			reply.Revision = nil
			if obj != nil {
				rev, err := structs.ReleaseRevisionFromObject(obj)
				if err != nil {
					return err
				}
				if rev.Resources, err = structs.DecodeReleaseResources(rev.Spec.Content); err != nil {
					return err
				}
				// clean room bugfix: only the resources the token may read are
				// returned (Variables carry their decrypted values), and the
				// encoded content only when nothing was left out.
				if !allowReleaseResourcesRead(aclObj, rev.Resources) {
					readable := make([]*structs.ReleaseResource, 0, len(rev.Resources))
					for _, res := range rev.Resources {
						if allowReleaseResourceRead(aclObj, res) {
							readable = append(readable, res)
						}
					}
					rev.Resources = readable
					rev.Spec.Content = ""
				}
				reply.Revision = rev
				reply.Index = obj.ModifyIndex
			} else {
				index, err := store.Index(state.TableCustomObjects)
				if err != nil {
					return err
				}
				reply.Index = max(1, index)
			}
			r.srv.setQueryMeta(&reply.QueryMeta)
			return nil
		}}
	return r.srv.blockingRPC(&opts)
}

// validateReleaseManager refuses a pack that names a manager the servers do
// not know (structs.ReleasePack.Manager; empty is the pack manager).
func validateReleaseManager(pack *structs.ReleasePack) error {
	if pack == nil {
		return nil
	}
	switch pack.Manager {
	case "", structs.ReleaseManagerPack, structs.ReleaseManagerRigger:
		return nil
	}
	return structs.NewErrRPCCodedf(http.StatusBadRequest, "unknown manager %q of the release: %q or %q",
		pack.Manager, structs.ReleaseManagerPack, structs.ReleaseManagerRigger)
}

// checkReleaseManager refuses an operation of one manager on a release whose
// newest revision another manager applied, unless the request adopts it
// (design/rig-integration.md 4.4 b): one release has one manager, so the pack
// manager and Rigger do not undo each other's work. rel is the release as
// read under the release lock, nil for a new one; pack the pack of the
// operation (for a rollback, that of the revision it restores).
func checkReleaseManager(rel *structs.Release, pack *structs.ReleasePack, adopt bool) error {
	if rel == nil || rel.Spec == nil || rel.Spec.Pack == nil || adopt {
		return nil
	}
	current, wanted := rel.Spec.Pack.ManagerName(), pack.ManagerName()
	if current == wanted {
		return nil
	}
	return structs.NewErrRPCCodedf(http.StatusConflict,
		"release %q is managed by %s: %s takes it over only when asked to (adopt; the flag -adopt)",
		rel.Name, current, wanted)
}

// checkReleaseOwner refuses an operation that gives the release of a stack
// to another owner (another stack, also one of the same name in another
// namespace, or none), unless the request adopts it: a stack prunes and
// destroys what it owns. A release no stack owns may become a stack's. rel
// is the release as read under the release lock, owner that of the
// operation (for a rollback, that of the revision it restores).
func checkReleaseOwner(rel *structs.Release, owner *structs.ReleaseOwner, adopt bool) error {
	if rel == nil || rel.Spec == nil || rel.Spec.Owner == nil || adopt || rel.Spec.Owner.Same(owner) {
		return nil
	}
	return structs.NewErrRPCCodedf(http.StatusConflict,
		"release %q belongs to the stack %s/%s: it is taken over only when asked to (adopt; the flag -adopt)",
		rel.Name, rel.Spec.Owner.Namespace, rel.Spec.Owner.Name)
}
