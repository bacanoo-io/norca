// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// maxParentDepth bounds the chain of parents boundPolicyJobID follows. The
// deepest chain is two: the launch of a periodic job that was dispatched
// from a periodic parameterized job.
const maxParentDepth = 3

// boundPolicyJobID returns the ID of the job whose bound ACL policies the
// allocations of job are granted (see resolvePoliciesForClaims): the job's
// own, else the first job of its chain of parents. A dispatched or periodic
// child gets its parent's; the launch of a periodic job dispatched from a
// periodic parameterized job gets the policies of the parameterized job
// (review finding MUK-24), not those of the dispatched job, which nobody
// binds policies to. A parent that is gone ends the chain at the last job
// known, which has none bound.
func boundPolicyJobID(snap *state.StateSnapshot, job *structs.Job) (string, error) {
	id, parent := job.ID, job.ParentID
	for depth := 0; parent != "" && depth < maxParentDepth; depth++ {
		id = parent
		p, err := snap.JobByID(nil, job.Namespace, parent)
		if err != nil {
			return "", err
		}
		if p == nil {
			break
		}
		parent = p.ParentID
	}
	return id, nil
}

// jobBoundPolicyNames returns the sorted names of the ACL policies bound to
// the job ID in the namespace, whatever group or task they name.
func jobBoundPolicyNames(snap *state.StateSnapshot, namespace, jobID string) ([]string, error) {
	iter, err := snap.ACLPolicyByJob(nil, namespace, jobID)
	if err != nil {
		return nil, err
	}
	var names []string
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		p := raw.(*structs.ACLPolicy)
		if p.JobACL == nil || p.JobACL.Namespace != namespace || p.JobACL.JobID != jobID {
			continue
		}
		names = append(names, p.Name)
	}
	slices.Sort(names)
	return names, nil
}

// heldPolicyNames returns the names of the ACL policies an identity holds.
// For an ACL token they are the policies it names and those of its roles,
// as resolveACLFromToken resolves them; for a workload identity, the
// policies bound to its job, group and task, which resolvePoliciesForClaims
// grants it. Any other identity holds none. A management token is not
// asked: it may do anything.
func (s *Server) heldPolicyNames(snap *state.StateSnapshot, identity *structs.AuthenticatedIdentity) (map[string]bool, error) {
	held := map[string]bool{}
	if identity == nil {
		return held, nil
	}
	if token := identity.GetACLToken(); token != nil {
		for _, name := range token.Policies {
			held[name] = true
		}
		for _, link := range token.Roles {
			role, err := snap.GetACLRoleByID(nil, link.ID)
			if err != nil {
				return nil, err
			}
			if role == nil {
				continue
			}
			for _, p := range role.Policies {
				held[p.Name] = true
			}
		}
		return held, nil
	}
	if claims := identity.GetClaims(); claims != nil {
		policies, err := s.resolvePoliciesForClaims(claims)
		if err != nil {
			return nil, err
		}
		for _, p := range policies {
			held[p.Name] = true
		}
	}
	return held, nil
}

// jobRunsChanged reports whether registering args.Job changes the job as it
// is stored: the comparison of Job.SpecChanged, without the fields that
// Job.Register sets or clears itself and that don't change what runs (the
// accessor of the submitting token, the Vault and Consul tokens) and with
// the task group counts Job.Register keeps (keepScaledCounts).
func jobRunsChanged(existing *structs.Job, args *structs.JobRegisterRequest) bool {
	if existing == nil {
		return true
	}
	job := args.Job.Copy()
	job.NomadTokenID = existing.NomadTokenID
	job.VaultToken, job.ConsulToken = existing.VaultToken, existing.ConsulToken
	keepScaledCounts(existing, job, args.PreserveCounts, args.ResetCounts)
	return existing.SpecChanged(job)
}

// checkJobBoundPolicies authorizes a registration of a job that has ACL
// policies bound to it (review finding JOG-2). resolvePoliciesForClaims
// grants those policies to every allocation of the job, whoever registered
// it, so a token that may submit jobs could otherwise run tasks of its own
// under them, in other namespaces too. A registration (a new job, an
// update, a revert, a release apply) that changes the job in any way needs
// a token that holds each policy bound to the job: by name, through one of
// its roles, or a management token. Not only the tasks count: meta reaches
// them through interpolation, and datacenters, node pools and constraints
// choose their nodes. A job registered first under an ID that has policies
// bound to it needs them too. Registering the job exactly as it is changes
// nothing and needs none of them.
//
// existing is the stored job, nil for a new one. aclObj is nil when ACLs
// are disabled.
func (j *Job) checkJobBoundPolicies(snap *state.StateSnapshot, aclObj *acl.ACL, args *structs.JobRegisterRequest, existing *structs.Job) error {
	denied, err := j.srv.missingBoundPolicies(snap, aclObj, args.GetIdentity(), args.Job)
	if err != nil || denied == nil {
		return err
	}
	if !jobRunsChanged(existing, args) {
		return nil
	}
	return denied
}

// boundPoliciesNotHeld returns the ID of the job whose bound ACL policies the
// allocations of job are granted (boundPolicyJobID) and the quoted names of
// those policies the identity doesn't hold. missing is empty when the
// identity holds them all, when none are bound, and when aclObj is nil (ACLs
// disabled) or a management ACL.
func (s *Server) boundPoliciesNotHeld(snap *state.StateSnapshot, aclObj *acl.ACL,
	identity *structs.AuthenticatedIdentity, job *structs.Job) (boundID string, missing []string, err error) {

	if aclObj == nil || aclObj.IsManagement() {
		return "", nil, nil
	}
	boundID, err = boundPolicyJobID(snap, job)
	if err != nil {
		return "", nil, err
	}
	bound, err := jobBoundPolicyNames(snap, job.Namespace, boundID)
	if err != nil || len(bound) == 0 {
		return boundID, nil, err
	}
	held, err := s.heldPolicyNames(snap, identity)
	if err != nil {
		return boundID, nil, err
	}
	for _, name := range bound {
		if !held[name] {
			missing = append(missing, strconv.Quote(name))
		}
	}
	return boundID, missing, nil
}

// missingBoundPolicies returns as denied the 403 error of
// checkJobBoundPolicies when ACL policies are bound to the job and the
// identity doesn't hold all of them, whether or not the registration would
// change the job; denied is nil when the identity may change it. err is a
// failure to read the state.
func (s *Server) missingBoundPolicies(snap *state.StateSnapshot, aclObj *acl.ACL,
	identity *structs.AuthenticatedIdentity, job *structs.Job) (denied, err error) {

	boundID, missing, err := s.boundPoliciesNotHeld(snap, aclObj, identity, job)
	if err != nil || len(missing) == 0 {
		return nil, err
	}
	to := "it"
	switch boundID {
	case job.ID:
	case job.ParentID:
		to = "its parent job " + strconv.Quote(boundID)
	default:
		to = "the job " + strconv.Quote(boundID) + " its parent comes from"
	}
	return structs.NewErrRPCCodedf(http.StatusForbidden,
		"%s: job %q runs with the ACL policies bound to %s, so a token that changes it must hold them; the token doesn't hold %s",
		structs.ErrPermissionDenied, job.ID, to, strings.Join(missing, ", ")), nil
}

// releaseJobBoundPolicies applies the rule of checkJobBoundPolicies to a job
// of a release before the release applies anything (the release permission
// check, SEC-5): the job as Job.Register would store it, after the
// admission controllers, is compared with the stored one. It returns the
// 403 error when the caller doesn't hold the policies bound to the job and
// the job is new or would change. Job.Register checks again when the job is
// applied.
func (s *Server) releaseJobBoundPolicies(snap *state.StateSnapshot, aclObj *acl.ACL,
	args structs.RequestWithIdentity, job *structs.Job) error {

	denied, err := s.missingBoundPolicies(snap, aclObj, args.GetIdentity(), job)
	if err != nil || denied == nil {
		return err
	}
	existing, err := snap.JobByID(nil, job.Namespace, job.ID)
	if err != nil {
		return err
	}
	if existing == nil {
		return denied
	}

	// Prepare the job as Job.Plan does: the admission controllers, the
	// scaling policy IDs.
	req := &structs.JobPlanRequest{
		Job:          job.Copy(),
		WriteRequest: structs.WriteRequest{Region: s.Region(), Namespace: job.Namespace},
	}
	req.SetIdentity(args.GetIdentity())
	ep := NewJobEndpoints(s, nil)
	prepared, _, err := ep.admissionControllers(req.Job, &admissionRequest{
		operation: structs.AdmissionOperationPlan, args: req})
	if err != nil {
		return err
	}
	if err := propagateScalingPolicyIDs(existing, prepared); err != nil {
		return err
	}
	if !jobRunsChanged(existing, &structs.JobRegisterRequest{Job: prepared}) {
		return nil
	}
	return denied
}

// steerRevertBoundPolicies authorizes a request that steers the automatic
// revert of a job (review finding JOG-17, option C): marking a version
// stable or unstable (Job.Stable), failing a deployment (Deployment.Fail),
// or setting the health of its allocations (Deployment.SetAllocHealth). For
// a job with ACL policies bound to it, such a request needs a token that
// holds them, or a management token, as a registration that changes the
// job does (checkJobBoundPolicies): the revert registers a stable version
// again without a token, and with the server option
// auto_revert_bound_policies = "any_stable" it may be a version from before
// the binding. Job.Scale runs the same guard when it starts a deployment of
// a version with auto_revert. A request that can lead to a revert also needs
// the rights the scaling policies of the version the revert would register
// ask of a registration (steerRevertScalingNamespaces); canRevert decides
// that for the job's current version, and nil means it can. mark is the
// change of a Job.Stable request, nil for the other requests. It returns nil
// for a job that doesn't exist; the caller reports that.
func (s *Server) steerRevertBoundPolicies(snap *state.StateSnapshot, aclObj *acl.ACL,
	identity *structs.AuthenticatedIdentity, namespace, jobID string, mark *stabilityMark, canRevert revertCheck) error {

	if aclObj == nil || aclObj.IsManagement() {
		return nil
	}
	job, err := snap.JobByID(nil, namespace, jobID)
	if err != nil || job == nil {
		return err
	}
	denied, err := s.missingBoundPolicies(snap, aclObj, identity, job)
	if err != nil {
		return err
	}
	if denied != nil {
		return denied
	}
	if canRevert != nil {
		reverts, err := canRevert(job)
		if err != nil || !reverts {
			return err
		}
	}
	return s.steerRevertScalingNamespaces(snap, aclObj, job, mark)
}

// revertCheck reports whether a steering request can lead to an automatic
// revert of the job, given its current version.
type revertCheck func(job *structs.Job) (bool, error)

// failureReverts is the revertCheck of a request that fails the deployment:
// its failure registers the latest stable version again when a group of the
// deployment has auto_revert in its state (copied from the update block when
// the deployment started), or the failed group's update block in the job's
// current version sets it. The deployment watcher reads both; either is
// taken here, for any group, and so is auto_revert on the job's own update
// block.
func failureReverts(d *structs.Deployment) revertCheck {
	return func(job *structs.Job) (bool, error) {
		return deploymentAutoReverts(d) || armsAutoRevert(job), nil
	}
}

// stabilityReverts is the revertCheck of Job.Stable: the flags choose the
// version a revert registers, and a revert can follow when the job's
// current version has auto_revert, or an active deployment of the job has
// it (a deployment of an older version may still run). Otherwise no revert
// can follow from the flags alone: a later registration or scale that arms
// auto_revert is checked against the revert target of its own time. The
// current version is both the job as stored and its newest version: marking
// an older version stores a copy of it in the job's place.
func stabilityReverts(snap *state.StateSnapshot) revertCheck {
	return func(job *structs.Job) (bool, error) {
		if armsAutoRevert(job) {
			return true, nil
		}
		versions, err := snap.JobVersionsByID(nil, job.Namespace, job.ID)
		if err != nil {
			return false, err
		}
		if len(versions) > 0 && armsAutoRevert(versions[0]) {
			return true, nil
		}
		deployments, err := snap.DeploymentsByJobID(nil, job.Namespace, job.ID, true)
		if err != nil {
			return false, err
		}
		for _, d := range deployments {
			if d.Active() && deploymentAutoReverts(d) {
				return true, nil
			}
		}
		return false, nil
	}
}

// deploymentAutoReverts reports whether a group of the deployment has
// auto_revert in its state.
func deploymentAutoReverts(d *structs.Deployment) bool {
	for _, ds := range d.TaskGroups {
		if ds != nil && ds.AutoRevert {
			return true
		}
	}
	return false
}

// neverReverts is the revertCheck of a request that cannot fail a
// deployment, such as reporting healthy allocations only.
func neverReverts(*structs.Job) (bool, error) { return false, nil }
