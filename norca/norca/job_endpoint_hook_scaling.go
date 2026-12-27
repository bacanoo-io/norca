// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	multierror "github.com/hashicorp/go-multierror"
)

// jobScalingHook handles the typed scaling policies of the built-in
// autoscaler at submission.
//
// The mutator fills the typed policy of every task group scaling policy from
// its untyped policy document when no typed field is set, so existing jobs
// and jobspecs keep working unchanged. The validator (jobScalingValidate in
// the design) rejects invalid policies of the builtin engine, so a faulty
// policy is reported by job plan and job run instead of the autoscaler's log.
type jobScalingHook struct {
	srv *Server
}

func (jobScalingHook) Name() string {
	return "scaling"
}

// Mutate gives the policy of every task group's scaling block the group as
// its target and fills the typed scaling policies. Errors in the policy
// documents are reported by Validate.
//
// The policy of a group's scaling block scales the count of that group and
// nothing else (a custom object it scales instead is named in its policy
// document, a node group's policy is derived by the servers and belongs to
// no job). The HTTP API sets the target this way; a target sent over RPC
// would otherwise be stored as sent and could name the group of another
// namespace or job, whose policy it would replace, or a node group.
func (jobScalingHook) Mutate(job *structs.Job) (*structs.Job, []error, error) {
	for _, tg := range job.TaskGroups {
		if tg.Scaling != nil {
			tg.Scaling.TargetTaskGroup(job, tg)
			_ = tg.Scaling.FillTypedPolicy()
		}
	}
	return job, nil, nil
}

// Validate validates the scaling policies of the builtin engine. A policy
// without a check only bounds the count (autoscaler.BoundsOnly): it is not a
// policy of an engine and needs no enabled autoscaler.
func (h jobScalingHook) Validate(job *structs.Job) ([]error, error) {
	cfg := h.srv.autoscalerConfig()
	var mErr *multierror.Error

	for _, tg := range job.TaskGroups {
		p := tg.Scaling
		if p == nil || autoscaler.BoundsOnly(p) ||
			autoscaler.PolicyEngine(p, cfg.DefaultEngine) != structs.ScalingPolicyEngineBuiltin {
			continue
		}
		if p.Enabled && !cfg.Enabled {
			mErr = multierror.Append(mErr, fmt.Errorf(
				"task group %q: scaling policy uses the builtin engine, but the built-in autoscaler is not enabled on the servers",
				tg.Name))
		}
		// The count of such a group is per node, and the values are those of
		// the allocations of all nodes.
		if object, err := autoscaler.PolicyObjectTarget(p); job.Type == structs.JobTypeSysBatch && object == nil && err == nil {
			mErr = multierror.Append(mErr, fmt.Errorf("task group %q: the built-in autoscaler does not scale jobs of type %q, "+
				"their count is per node (min and max alone are allowed)", tg.Name, job.Type))
		}
		for _, err := range []error{autoscaler.ValidatePolicy(p, cfg), autoscaler.ValidateAppMetricNames(tg)} {
			if err == nil {
				continue
			}
			if me, ok := err.(*multierror.Error); ok {
				for _, e := range me.Errors {
					mErr = multierror.Append(mErr, fmt.Errorf("task group %q: scaling policy invalid: %w", tg.Name, e))
				}
			} else {
				mErr = multierror.Append(mErr, fmt.Errorf("task group %q: scaling policy invalid: %w", tg.Name, err))
			}
		}

		for _, task := range tg.Tasks {
			for _, tp := range task.ScalingPolicies {
				if tp != nil && tp.Engine == structs.ScalingPolicyEngineBuiltin {
					mErr = multierror.Append(mErr, fmt.Errorf(
						"task %q: task scaling policies are not supported by the builtin engine", task.Name))
				}
			}
		}
	}

	return nil, mErr.ErrorOrNil()
}

// checkScalingNamespaces refuses a scaling policy of the job that reads or
// scales across the job's namespace with rights the token does not hold
// there. The values a policy reads show in its status, and its scaling runs
// with the autoscaler's identity, so the submitter must hold what reading and
// scaling there needs:
//
//   - a check that names a task group of another namespace through the
//     /<group>/<job>@<namespace> suffix needs read-job in that namespace;
//   - a target block in the policy document whose values, over the Target the
//     servers set, name a task group of another namespace needs read-job and
//     scale-job there (submit-job also does, as for Job.Scale): the checks of
//     the evaluated policy read that group, and an engine may scale it;
//   - a custom-object target in another namespace needs read-job there and
//     the write capability on its kind there, the one CustomObject.Scale
//     checks;
//   - a custom-object target of a cluster-scoped kind is in no namespace: it
//     needs both by the rules of the namespace "*", whatever namespace it
//     names.
//
// A kind store does not know is taken as namespaced here, so that the
// refusal of the token comes first; checkScalingObjectKinds then refuses the
// target for the unknown kind. Without ACLs
// (aclObj nil) and for a management token everything is allowed. The error
// wraps structs.ErrPermissionDenied and names the group of the policy, the
// check and the namespace; nothing in it depends on what exists in the other
// namespace.
func checkScalingNamespaces(aclObj *acl.ACL, store *state.StateStore, job *structs.Job) error {
	if aclObj == nil || aclObj.IsManagement() || job == nil {
		return nil
	}
	for _, tg := range job.TaskGroups {
		if tg.Scaling == nil {
			continue
		}
		// Every check an engine may evaluate, from the typed policy and from
		// the document, whatever its source: a source may be configured as
		// a nomad-apm one after the job is registered.
		for _, ref := range autoscaler.SuffixedCheckGroupRefs(tg.Scaling) {
			ns := ref.Group.Namespace
			if ns == job.Namespace || allowReadJobIn(aclObj, ns) {
				continue
			}
			return &scalingDenial{reason: fmt.Sprintf(
				"scaling policy of group %q: check %q reads namespace %q, which needs read-job there", tg.Name, ref.Check, ns)}
		}
		for _, ref := range autoscaler.PolicyJobTargets(tg.Scaling) {
			ns := ref.Namespace
			if ns == job.Namespace || (allowReadJobIn(aclObj, ns) && allowScaleJobIn(aclObj, ns)) {
				continue
			}
			return &scalingDenial{reason: fmt.Sprintf("scaling policy of group %q: the target block of the policy "+
				"names namespace %q, which needs read-job and scale-job there", tg.Name, ns)}
		}
		if err := checkScalingObjectTarget(aclObj, store, job, tg.Name, tg.Scaling); err != nil {
			return err
		}
	}
	return nil
}

// scalingDenial is a refusal of checkScalingNamespaces. It wraps
// structs.ErrPermissionDenied; reason says what is refused.
type scalingDenial struct {
	reason string
}

func (e *scalingDenial) Error() string {
	return structs.ErrPermissionDenied.Error() + ": " + e.reason
}

func (e *scalingDenial) Unwrap() error {
	return structs.ErrPermissionDenied
}

// checkScalingObjectTarget checks the custom-object target of the policy of
// a group, see checkScalingNamespaces. A policy without one, or with an
// invalid target block, which scales nothing, passes.
func checkScalingObjectTarget(aclObj *acl.ACL, store *state.StateStore, job *structs.Job, group string, p *structs.ScalingPolicy) error {
	o, err := autoscaler.PolicyObjectTarget(p)
	if err != nil || o == nil {
		return nil
	}
	kindRef := o.KindRef()
	kind, err := store.ObjectKindByName(nil, o.Group, o.Kind)
	if err != nil {
		return err
	}
	if kind != nil && !kind.Namespaced {
		if aclObj.AllowClusterNamespaceOperation(acl.NamespaceCapabilityReadJob) &&
			aclObj.AllowObjectOperation(acl.ObjectClusterNamespace, kindRef, acl.ObjectCapabilityWrite) {
			return nil
		}
		return &scalingDenial{reason: fmt.Sprintf("scaling policy of group %q: the custom-object target of a cluster-scoped kind "+
			"needs read-job and the write capability on %s in namespace %q", group, kindRef, acl.ObjectClusterNamespace)}
	}
	if o.Namespace == job.Namespace {
		return nil
	}
	if allowReadJobIn(aclObj, o.Namespace) &&
		aclObj.AllowObjectOperation(o.Namespace, kindRef, acl.ObjectCapabilityWrite) {
		return nil
	}
	return &scalingDenial{reason: fmt.Sprintf("scaling policy of group %q: the custom-object target in namespace %q "+
		"needs read-job and the write capability on %s there", group, o.Namespace, kindRef)}
}

// errUnknownScalingKind is wrapped by the refusal of a custom-object target
// whose kind the servers do not know.
var errUnknownScalingKind = errors.New("unknown kind")

// checkScalingObjectKinds refuses a scaling policy of the job whose
// custom-object target names a kind that store does not know. Whether the
// object is namespaced, and so which rights its scaling needs, is the kind's
// to say: a target is accepted only once its kind is registered. It is a
// rule of the job, not of the token: it applies without ACLs and to a
// management token too. The error wraps errUnknownScalingKind.
func checkScalingObjectKinds(store *state.StateStore, job *structs.Job) error {
	if job == nil {
		return nil
	}
	for _, tg := range job.TaskGroups {
		if tg.Scaling == nil {
			continue
		}
		o, err := autoscaler.PolicyObjectTarget(tg.Scaling)
		if err != nil || o == nil {
			continue
		}
		kind, err := store.ObjectKindByName(nil, o.Group, o.Kind)
		if err != nil {
			return err
		}
		if kind == nil {
			return fmt.Errorf("scaling policy of group %q: %w %s; register the kind first",
				tg.Name, errUnknownScalingKind, o.KindRef())
		}
	}
	return nil
}

// codedScalingNamespaceError returns the refusal of checkScalingNamespaces
// as a coded 403, and any other error, such as one of the state, as it is.
func codedScalingNamespaceError(err error) error {
	if errors.Is(err, structs.ErrPermissionDenied) {
		return structs.NewErrRPCCoded(http.StatusForbidden, err.Error())
	}
	return err
}

// stabilityMark is the change of a Job.Stable request: the version and the
// stability it is given.
type stabilityMark struct {
	version uint64
	stable  bool
}

// steerRevertScalingNamespaces authorizes a request that steers the
// automatic revert of a job (Job.Stable, Deployment.Fail, Deployment.Promote,
// Deployment.SetAllocHealth, Job.Register of a version that arms
// auto_revert, and Job.Scale that starts a deployment of such a version)
// for the scaling policies of the version the
// revert would register again: a revert registers it through Raft without a
// token, so the token that chooses or starts it needs what a registration of
// that version needs from it (checkScalingNamespaces). The version is the
// latest stable one that does not wait for approval, after mark is applied
// when it is not nil; the bound-policy rule of the deployment watcher, which
// may refuse that version, is not taken into account, so the check is not
// weaker than the revert. job is the job the revert would replace: the
// stored job, or the version a registration is about to store.
func (s *Server) steerRevertScalingNamespaces(snap *state.StateSnapshot, aclObj *acl.ACL, job *structs.Job, mark *stabilityMark) error {
	if aclObj == nil || aclObj.IsManagement() || job == nil {
		return nil
	}
	versions, err := snap.JobVersionsByID(nil, job.Namespace, job.ID)
	if err != nil {
		return err
	}
	var target *structs.Job
	for _, v := range versions {
		stable := v.Stable
		if mark != nil && v.Version == mark.version {
			stable = mark.stable
		}
		if stable && !v.Gated {
			target = v
			break
		}
	}
	// The deployment watcher reverts only to a version whose spec differs
	// from the job's: a target with the job's own spec, such as the current
	// version itself, registers nothing again.
	if target == nil || !job.SpecChanged(target) {
		return nil
	}
	err = checkScalingNamespaces(aclObj, &snap.StateStore, target)
	var denial *scalingDenial
	if !errors.As(err, &denial) {
		return err
	}
	return structs.NewErrRPCCoded(http.StatusForbidden, fmt.Sprintf(
		"%s: the automatic revert of job %q would register version %d again: %s",
		structs.ErrPermissionDenied, job.ID, target.Version, denial.reason))
}

// codedScalingKindError returns the refusal of checkScalingObjectKinds as a
// coded 400, and any other error as it is.
func codedScalingKindError(err error) error {
	if errors.Is(err, errUnknownScalingKind) {
		return structs.NewErrRPCCoded(http.StatusBadRequest, err.Error())
	}
	return err
}

// allowReadJobIn reports whether the token may read the jobs of the
// namespace. The wildcard "*" is taken as every namespace, which only the
// rules of the namespace "*" grant: AllowNsOp would allow it when any one
// namespace does.
func allowReadJobIn(aclObj *acl.ACL, ns string) bool {
	if ns == structs.AllNamespacesSentinel {
		return aclObj.AllowClusterNamespaceOperation(acl.NamespaceCapabilityReadJob)
	}
	return aclObj.AllowNsOp(ns, acl.NamespaceCapabilityReadJob)
}

// allowScaleJobIn reports whether the token may scale the jobs of the
// namespace, by the rule of Job.Scale: scale-job or submit-job. The wildcard
// "*" is taken as every namespace, see allowReadJobIn.
func allowScaleJobIn(aclObj *acl.ACL, ns string) bool {
	if ns == structs.AllNamespacesSentinel {
		return aclObj.AllowClusterNamespaceOperation(acl.NamespaceCapabilityScaleJob) ||
			aclObj.AllowClusterNamespaceOperation(acl.NamespaceCapabilitySubmitJob)
	}
	return aclObj.AllowNsOp(ns, acl.NamespaceCapabilityScaleJob) ||
		aclObj.AllowNsOp(ns, acl.NamespaceCapabilitySubmitJob)
}

// armsAutoRevert reports whether a registration of the job lets a failed
// deployment of it register the latest stable version again: a group's
// update block sets auto_revert. The update block of the job is merged into
// those of its groups before a job reaches the servers; one set on the job
// is still counted.
func armsAutoRevert(job *structs.Job) bool {
	if job == nil {
		return false
	}
	if job.Update.AutoRevert {
		return true
	}
	for _, tg := range job.TaskGroups {
		if tg.Update != nil && tg.Update.AutoRevert {
			return true
		}
	}
	return false
}

// scaleStartsRevertingDeployment reports whether scaling the group of the job
// to count may make the scheduler start a deployment of the job's version
// whose failure registers the latest stable version again. The scheduler
// starts a deployment for a group with a count above 0 and no allocation of
// the version yet: a version registered at count 0 has none, and a scale up
// from there starts one. A group that runs an allocation of the version
// (same Version and CreateIndex) gets none. The failure reverts when an
// update block of the version sets auto_revert (armsAutoRevert). Where the
// scheduler may decide either way, the answer is yes: an allocation that
// stopped is not counted, and the auto_revert of any group, or of the job's
// own update block, counts. One case answers no although the scheduler may
// start a deployment state for the group: it treats the spec as updated for
// the whole evaluation when another group has in-place updates pending, so
// a group that runs the version can get one too. That happens only before
// the evaluation of the version's own registration has run, and that
// registration ran the steering guard if it armed auto_revert.
func scaleStartsRevertingDeployment(snap *state.StateSnapshot, job *structs.Job, group string, count int64) (bool, error) {
	if count <= 0 || !armsAutoRevert(job) {
		return false, nil
	}
	allocs, err := snap.AllocsByJob(nil, job.Namespace, job.ID, false)
	if err != nil {
		return false, err
	}
	for _, a := range allocs {
		if a.TaskGroup == group && !a.TerminalStatus() && a.Job != nil &&
			a.Job.Version == job.Version && a.Job.CreateIndex == job.CreateIndex {
			return false, nil
		}
	}
	return true, nil
}

// autoscalerConfig returns the current configuration of the built-in
// autoscaler.
func (s *Server) autoscalerConfig() *autoscaler.Config {
	if s.autoscaler != nil {
		return s.autoscaler.Config()
	}
	if s.config.Autoscaler != nil {
		return s.config.Autoscaler.Copy()
	}
	return autoscaler.DefaultConfig()
}

// isAutoscalerScaling reports whether a request to scale the group is the
// built-in autoscaler's own, for a policy of its engine. byAutoscaler is
// whether its identity sent the request (Server.isAutoscalerRequest).
func isAutoscalerScaling(group *structs.TaskGroup, byAutoscaler bool, defaultEngine string) bool {
	return byAutoscaler && group.Scaling != nil &&
		autoscaler.PolicyEngine(group.Scaling, defaultEngine) == structs.ScalingPolicyEngineBuiltin
}

// scaleBlockedByDeployment reports whether an active deployment of the job
// blocks scaling the group from prev to count. Scaling is blocked during an
// active deployment, except scaling up when scale_during_deployment of the
// group's policy is "up_only" and no canary waits for promotion. A policy
// that does not set it allows the built-in autoscaler's own scaling of a
// policy of its engine (isOwn) to scale up, and nothing else
// (autoscaler.ScaleDuringDeployment). A deployment that waits for approval
// blocks all scaling, the autoscaler's own too (Norca): nothing of the
// version is placed before an operator approves it.
func scaleBlockedByDeployment(deployment *structs.Deployment, job *structs.Job,
	group *structs.TaskGroup, prev, count int64, isOwn bool) bool {

	if deployment == nil || !deployment.Active() || deployment.JobCreateIndex != job.CreateIndex {
		return false
	}
	if deployment.Status == structs.DeploymentStatusPending || group.Scaling == nil || count <= prev {
		return true
	}
	// Policies stored before the typed policy existed only have the
	// untyped document.
	p, _ := autoscaler.TypedPolicy(group.Scaling)
	if autoscaler.ScaleDuringDeployment(p, isOwn) != structs.ScaleDuringDeploymentUpOnly {
		return true
	}
	for _, ds := range deployment.TaskGroups {
		if ds != nil && ds.DesiredCanaries > 0 && !ds.Promoted {
			return true
		}
	}
	return false
}

// keepScaledCounts keeps the task group counts of the stored job in a new
// version of it, before the new version is registered or planned.
//
// The count of a group that an enabled scaling policy scales, in the stored
// job and in the new one, belongs to the policy: the count of the job spec
// was right when the job was written and is not what the load needs now.
// Such a group keeps its count, brought within the bounds of the new policy,
// unless reset says to take the job spec's. Without a policy in both, or
// with a disabled one, the job spec's count is taken, as it always was.
//
// preserveAll keeps the count of every group that exists in both versions,
// with or without a policy (PreserveCounts).
//
// It runs after the validation, so a count that was stored before the largest
// count of a group had a limit is brought within it here, and before the
// admission policies and the validating webhooks, which decide on the job as it
// will be stored. It returns the counts that it changed for them; not one that
// the bounds of the new policy raised, for which the new version asks itself. What
// the other groups ask for above the stored job is returned with them.
func keepScaledCounts(existing, updated *structs.Job, preserveAll, reset bool) (kept keptCounts) {
	if existing == nil || updated == nil {
		return keptCounts{}
	}
	kept.running = existing
	for _, tg := range updated.TaskGroups {
		old := existing.LookupTaskGroup(tg.Name)
		if old == nil {
			kept.more = append(kept.more, fmt.Sprintf("group %q is new, with a count of %d", tg.Name, tg.Count))
			continue
		}
		fileCount, scaled := tg.Count, isScaledGroup(old) && isScaledGroup(tg)
		switch {
		case preserveAll:
			tg.Count = int(min(max(int64(old.Count), 0), structs.MaxTaskGroupCount))
		case !reset && scaled:
			count := min(max(int64(old.Count), tg.Scaling.Min), tg.Scaling.Max)
			tg.Count = int(count)
		}
		more := newAllocAsk(tg).moreThan(newAllocAsk(old))
		if tg.Count != fileCount && tg.Count <= old.Count {
			kept.groups = append(kept.groups, keptCount{
				group: tg.Name, count: tg.Count, fileCount: fileCount,
				preserved: preserveAll, scaled: scaled, more: more,
			})
			continue
		}
		if tg.Count > old.Count {
			kept.more = append(kept.more, fmt.Sprintf("group %q has a count of %d instead of %d", tg.Name, tg.Count, old.Count))
		}
		if len(more) > 0 {
			kept.more = append(kept.more, fmt.Sprintf("each allocation of group %q asks for more than in the running version: %s",
				tg.Name, strings.Join(more, ", ")))
		}
	}
	return kept
}

// isScaledGroup reports whether an enabled scaling policy scales the count
// of the task group, whichever engine evaluates it.
func isScaledGroup(tg *structs.TaskGroup) bool {
	p := tg.Scaling
	return p != nil && p.Enabled && (p.Type == "" || p.Type == structs.ScalingPolicyTypeHorizontal)
}

// scaledByPolicyWarning is the warning of a count changed by someone else
// than the built-in autoscaler on a group that an enabled policy of the
// built-in engine scales. The change is made: it may be what an emergency
// needs. But the policy decides the count again once its cooldown, which the
// change starts, is over.
const scaledByPolicyWarning = "the count of this task group is decided by an enabled scaling policy of the " +
	"built-in autoscaler: the policy will set the count again after its cooldown. Disable the policy " +
	"or change its bounds to keep a count"

// handMadeScalingWarning returns scaledByPolicyWarning when a request to
// change the count of the group is not the built-in autoscaler's own and the
// group is scaled by an enabled policy of the built-in engine; "" otherwise.
// byAutoscaler is whether the autoscaler's identity sent the request.
func handMadeScalingWarning(group *structs.TaskGroup, args *structs.JobScaleRequest, byAutoscaler bool, defaultEngine string) string {
	if args.Count == nil || !isScaledGroup(group) || byAutoscaler || autoscaler.BoundsOnly(group.Scaling) {
		return ""
	}
	if autoscaler.PolicyEngine(group.Scaling, defaultEngine) != structs.ScalingPolicyEngineBuiltin {
		return ""
	}
	return scaledByPolicyWarning
}
