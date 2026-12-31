// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/state/paginator"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/golang/snappy"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-memdb"
	"github.com/hashicorp/go-metrics"
	"github.com/hashicorp/go-multierror"
	"github.com/hashicorp/go-set"
	"github.com/hashicorp/go-version"
)

const (
	// RegisterEnforceIndexErrPrefix is the prefix to use in errors caused by
	// enforcing the job modify index during registers.
	RegisterEnforceIndexErrPrefix = "Enforcing job modify index"

	// DispatchPayloadSizeLimit is the maximum size of the uncompressed input
	// data payload.
	DispatchPayloadSizeLimit = 16 * 1024

	// DispatchIDPrefixTemplateLimit is the maximum length in bytes of the
	// IdPrefixTemplate of a dispatch, which becomes part of the ID of the
	// dispatched job (Norca).
	DispatchIDPrefixTemplateLimit = 128

	// DispatchMetaSizeLimit is the maximum combined size in bytes of the keys
	// and values of the meta of a dispatch, apart from the payload (Norca).
	DispatchMetaSizeLimit = 16 * 1024
)

// ErrMultipleNamespaces is returned when a job uses Vault namespaces while the
// Vault configuration requires a token to submit the job.
var ErrMultipleNamespaces = errors.New("Vault namespaces in a job are not supported when the server requires a Vault token")

var (
	// allowRescheduleTransition is the transition that allows failed
	// allocations to be force rescheduled. We create a one off
	// variable to avoid creating a new object for every request.
	allowForceRescheduleTransition = &structs.DesiredTransition{
		ForceReschedule: pointer.Of(true),
	}
)

// Job endpoint is used for job interactions
type Job struct {
	srv    *Server
	ctx    *RPCContext
	logger hclog.Logger

	// builtin admission controllers
	mutators   []jobMutator
	validators []jobValidator
}

// jobBuiltinMutators returns the built-in mutators that run before the
// mutating admission webhooks, in their order. They run again on a job a
// webhook patched (admissionWebhookMutator): each of them leaves a job it
// has already seen as it is, as a job that is registered again shows.
func jobBuiltinMutators(s *Server) []jobMutator {
	return []jobMutator{
		&jobCanonicalizer{srv: s},
		jobVaultNamespaceDefaulter{},
		jobScalingHook{srv: s},
		jobConnectHook{},
		jobMTLSHook{srv: s},
		jobExposeCheckHook{},
		jobImpliedConstraints{srv: s},
		jobNodePoolMutatingHook{srv: s},
		jobSecretsHook{srv: s},
	}
}

// NewJobEndpoints creates a new job endpoint with builtin admission controllers
func NewJobEndpoints(s *Server, ctx *RPCContext) *Job {
	return &Job{
		srv:    s,
		ctx:    ctx,
		logger: s.logger.Named("job"),
		mutators: append(jobBuiltinMutators(s),
			admissionWebhookMutator{srv: s},
			jobVMHook{srv: s},                // after the webhooks, which may choose the image
			jobDiscoveryDefaultsHook{srv: s}, // after the webhooks, which may add services
			jobQuotaMutatingHook{srv: s},
		),
		validators: []jobValidator{
			jobConnectHook{},
			jobConsulProviderHook{srv: s},
			jobExposeCheckHook{},
			jobVaultHook{srv: s},
			jobNamespaceConstraintCheckHook{srv: s},
			jobNodePoolValidatingHook{srv: s},
			jobAllocAffinityHook{srv: s},
			jobDisruptionHook{srv: s},
			jobRebalanceHook{},
			jobMTLSHook{srv: s},
			jobQuotaValidatingHook{srv: s},
			jobScalingHook{srv: s},
			jobNetworkPolicyHook{srv: s},
			jobSecretsHook{srv: s},
			jobVMHook{srv: s},
			jobReservedMetaHook{},
			&jobValidate{srv: s},
			&memoryOversubscriptionValidate{srv: s},
		},
	}
}

// checkJobEnforceIndex applies the check-and-set of a job registration
// (Norca): with enforce set, the JobModifyIndex of the stored job (existing)
// must be jmi, and with jmi 0 the job must not exist. The endpoint checks it
// on its snapshot, the FSM again when the registration is applied.
func checkJobEnforceIndex(existing *structs.Job, enforce bool, jmi uint64) error {
	switch {
	case !enforce:
		return nil
	case existing == nil && jmi != 0:
		return fmt.Errorf("%s %d: job does not exist", RegisterEnforceIndexErrPrefix, jmi)
	case existing != nil && jmi == 0:
		return fmt.Errorf("%s 0: job already exists", RegisterEnforceIndexErrPrefix)
	case existing != nil && jmi != existing.JobModifyIndex:
		return fmt.Errorf("%s %d: job exists with conflicting job modify index: %d",
			RegisterEnforceIndexErrPrefix, jmi, existing.JobModifyIndex)
	}
	return nil
}

// clearServerOwnedFields resets the fields of a job registration that only
// the server may set, before the request is checked or forwarded.
//
// The evaluation and the scaling fields are the server's: Job.Register
// creates the evaluation itself, and only Job.Scale, which applies its
// request without this endpoint, sets ScaleGroup and ScalingEvent. A
// caller's values would reach the FSM unchecked. So is the mark of the
// approval gate (Norca), which register sets later. With gate, the stability
// mark of the job is cleared too: a version is stable when its deployment
// succeeded, and a caller's value would let an unapproved version count as
// one that ran (review finding I2). Job.Revert passes no gate and keeps the
// stability of the version it brings back.
func clearServerOwnedFields(args *structs.JobRegisterRequest, gate bool) {
	args.Eval = nil
	args.ScaleGroup = ""
	args.ScalingEvent = nil
	if args.Job == nil {
		return
	}
	args.Job.Gated = false
	args.Job.WorkVersions = nil
	args.Job.Version = 0 // the state store counts on from the stored version
	if gate {
		args.Job.Stable = false
	}
}

// checkJobCaller refuses a caller without the capability in the namespace
// (Norca). It comes before any work on the job: the admission chain
// is work that anybody could ask for, and its errors are for those who may submit
// or read jobs.
func (j *Job) checkJobCaller(args structs.RequestWithIdentity, namespace, capability string) error {
	aclObj, err := j.srv.ResolveACL(args)
	if err != nil {
		return err
	}
	if aclObj != nil && !aclObj.AllowNsOp(namespace, capability) {
		return structs.ErrPermissionDenied
	}
	return nil
}

// checkJobEntries refuses a job with an empty entry in one of its lists
// (Norca), before anything reads them.
func checkJobEntries(job *structs.Job) error {
	if err := structs.CheckNilEntries(job); err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "invalid job: %v", err)
	}
	return nil
}

// checkRerun refuses Rerun for a job that has no finished work of its own.
func checkRerun(job *structs.Job, rerun bool) error {
	switch {
	case !rerun:
		return nil
	case job.Type != structs.JobTypeBatch:
		return structs.NewErrRPCCoded(http.StatusBadRequest, fmt.Sprintf("Rerun is for batch jobs, not for a %s job", job.Type))
	case job.IsPeriodic() || job.IsParameterized():
		return structs.NewErrRPCCoded(http.StatusBadRequest, "Rerun is not for a periodic or parameterized job: each job that it starts does all of its work")
	}
	return nil
}

// Register is used to upsert a job for scheduling
func (j *Job) Register(args *structs.JobRegisterRequest, reply *structs.JobRegisterResponse) error {
	return j.register(args, reply, true)
}

// register registers a job. With gate, the new version is marked gated
// (Job.Gated) when gatedVersion says so; Job.Revert registers without it, as
// a revert is itself the operator's decision.
func (j *Job) register(args *structs.JobRegisterRequest, reply *structs.JobRegisterResponse, gate bool) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	clearServerOwnedFields(args, gate)

	// The server that receives the job checks it first (Norca): an early
	// rejection, and the dry run of the placements. Not for a caller that may
	// not submit jobs, as this server knows it: its state may be behind, so the
	// leader answers.
	var capacity *structs.JobCapacityCheck
	if authErr == nil && !args.IsForwarded() && args.RequestRegion() == j.srv.config.Region &&
		j.checkJobCaller(args, args.RequestNamespace(), acl.NamespaceCapabilitySubmitJob) == nil {
		if err := checkJobEntries(args.Job); err != nil {
			return err
		}
		if j.srv.receivesForLeader(args) {
			if err := j.edgeValidateRegister(args); err != nil {
				return err
			}
		}
		if args.DryRunCapacity {
			capacity = j.capacityCheck(args)
		}
	}
	if done, err := j.srv.forward("Job.Register", args, args, reply); done {
		if err == nil && capacity != nil {
			reply.CapacityCheck = capacity
		}
		return err
	}
	reply.CapacityCheck = capacity
	j.srv.MeasureRPCRate("job", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "register"}, time.Now())

	// Validate the arguments
	if args.Job == nil {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "missing job for registration")
	}

	// defensive check; http layer and RPC requester should ensure namespaces are set consistently
	if args.RequestNamespace() != args.Job.Namespace {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "mismatched request namespace in request: %q, %q", args.RequestNamespace(), args.Job.Namespace)
	}

	// The rights that depend on the job are checked below, when it is
	// complete.
	if err := j.checkJobCaller(args, args.RequestNamespace(), acl.NamespaceCapabilitySubmitJob); err != nil {
		return err
	}
	if err := checkJobEntries(args.Job); err != nil {
		return err
	}

	if err := j.keepJobParent(args.RequestNamespace(), args.Job); err != nil {
		return err
	}

	// Run admission controllers
	job, warnings, err := j.admissionControllers(args.Job, &admissionRequest{
		operation: structs.AdmissionOperationRegister, args: args})
	if err != nil {
		return err
	}
	args.Job = job

	// Run the submission controller
	warnings = append(warnings, j.submissionController(args))

	// Attach the Nomad token's accessor ID so that deploymentwatcher
	// can reference the token later
	nomadACLToken, err := j.srv.ResolveSecretToken(args.AuthToken)
	if err != nil {
		return err
	}
	if nomadACLToken != nil {
		args.Job.NomadTokenID = nomadACLToken.AccessorID
	}

	// Set the warning message
	reply.Warnings = helper.MergeMultierrorWarnings(warnings...)

	// Check job submission permissions
	aclObj, err := j.srv.ResolveACL(args)
	if err != nil {
		return err
	} else if aclObj != nil {
		if !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilitySubmitJob) {
			return structs.ErrPermissionDenied
		}

		// Validate Volume Permissions
		for _, tg := range args.Job.TaskGroups {
			for _, vol := range tg.Volumes {
				switch vol.Type {
				case structs.VolumeTypeCSI:
					if !allowCSIMount(aclObj, args.RequestNamespace()) {
						return structs.ErrPermissionDenied
					}
				case structs.VolumeTypeHost:
					// If a volume is readonly, then we allow access if the user has ReadOnly
					// or ReadWrite access to the volume. Otherwise we only allow access if
					// they have ReadWrite access.
					if vol.ReadOnly {
						if !aclObj.AllowHostVolumeOperation(vol.Source, acl.HostVolumeCapabilityMountReadOnly) &&
							!aclObj.AllowHostVolumeOperation(vol.Source, acl.HostVolumeCapabilityMountReadWrite) {
							return structs.ErrPermissionDenied
						}
					} else {
						if !aclObj.AllowHostVolumeOperation(vol.Source, acl.HostVolumeCapabilityMountReadWrite) {
							return structs.ErrPermissionDenied
						}
					}
				default:
					return structs.ErrPermissionDenied
				}
			}

			for _, t := range tg.Tasks {
				for _, vm := range t.VolumeMounts {
					vol := tg.Volumes[vm.Volume]
					if vm.PropagationMode == structs.VolumeMountPropagationBidirectional &&
						!aclObj.AllowHostVolumeOperation(vol.Source, acl.HostVolumeCapabilityMountReadWrite) {
						return structs.ErrPermissionDenied
					}
				}

				if t.CSIPluginConfig != nil {
					if !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityCSIRegisterPlugin) {
						return structs.ErrPermissionDenied
					}
				}
			}
		}

		// Colocate and separate rules observe the jobs of their target namespaces
		if !allowAllocAffinityNamespaces(aclObj, args.Job) {
			return structs.ErrPermissionDenied
		}

		// secret_access bindings grant no more than the submitter holds (Norca)
		if err := checkSecretAccessGrants(aclObj, args.Job); err != nil {
			return err
		}

		// Scaling policies read and scale other namespaces only with the
		// submitter's rights there (Norca)
		if err := checkScalingNamespaces(aclObj, j.srv.State(), args.Job); err != nil {
			return codedScalingNamespaceError(err)
		}
	}

	// A custom-object target needs a registered kind, after the rights of
	// the token are checked (Norca)
	if err := checkScalingObjectKinds(j.srv.State(), args.Job); err != nil {
		return codedScalingKindError(err)
	}

	if ok, err := registrationsAreAllowed(aclObj, j.srv.State()); !ok || err != nil {
		j.logger.Warn("job registration is currently disabled for non-management ACL")
		return structs.ErrJobRegistrationDisabled
	}

	// Lookup the job
	snap, err := j.srv.State().Snapshot()
	if err != nil {
		return err
	}
	ws := memdb.NewWatchSet()
	existingJob, err := snap.JobByID(ws, args.RequestNamespace(), args.Job.ID)
	if err != nil {
		return err
	}
	if err := checkManagedJob(aclObj, args, existingJob); err != nil {
		return err
	}
	if err := checkJobParent(args.Job, existingJob); err != nil {
		return err
	}
	keepsOwnerMark, err := checkJobMarks(aclObj, existingJob, args.Job)
	if err != nil {
		return err
	}

	// If EnforceIndex set, check it before trying to apply; the FSM checks
	// it again when the registration is applied (Norca).
	if err := checkJobEnforceIndex(existingJob, args.EnforceIndex, args.JobModifyIndex); err != nil {
		return structs.NewErrRPCCoded(http.StatusConflict, err.Error())
	}

	// Validate job transitions if its an update
	if err := validateJobUpdate(existingJob, args.Job); err != nil {
		return refused(err)
	}

	// Ensure that all scaling policies have an appropriate ID
	if err := propagateScalingPolicyIDs(existingJob, args.Job); err != nil {
		return err
	}

	// A job with ACL policies bound to it is changed only by a token that
	// holds them (Norca); after the scaling policy IDs, before anything is
	// written.
	if err := j.checkJobBoundPolicies(snap, aclObj, args, existingJob); err != nil {
		return err
	}

	// A version that arms auto_revert lets its failed deployment register the
	// latest stable version again: the token needs the scaling rights of that
	// version (Norca).
	if armsAutoRevert(args.Job) {
		if err := j.srv.steerRevertScalingNamespaces(snap, aclObj, args.Job, nil); err != nil {
			return err
		}
	}

	// helper function that checks if the Consul token supplied with the job has
	// sufficient ACL permissions for:
	//   - registering services into namespace of each group
	//   - reading kv store of each group
	//   - establishing consul connect services
	checkConsulToken := func(usages map[string]*structs.ConsulUsage) error {
		if j.srv.config.ConsulConfig.AllowsUnauthenticated() {
			// if consul.allow_unauthenticated is enabled (which is the default)
			// just let the job through without checking anything
			return nil
		}

		ctx := context.Background()
		for namespace, usage := range usages {
			if err := j.srv.consulACLs.CheckPermissions(ctx, namespace, usage, args.Job.ConsulToken); err != nil {
				return refused(fmt.Errorf("job-submitter consul token denied: %w", err))
			}
		}

		return nil
	}

	// Enforce the job-submitter has a Consul token with necessary ACL permissions.
	if err := checkConsulToken(args.Job.ConsulUsages()); err != nil {
		return err
	}

	// The admission policies and the validating webhooks decide before
	// anything is written outside the cluster state: a job they deny
	// leaves no configuration entry in Consul.
	// Enforce the admission policies. Pass a copy of the job to prevent
	// them from altering it. PolicyOverride is ignored: admission policies
	// cannot be overridden.
	ns, err := snap.NamespaceByName(nil, args.RequestNamespace())
	if err != nil {
		return err
	}
	// They decide on the job as it will be stored: with the task group counts
	// that are not the job file's to set, those of the groups an enabled
	// scaling policy scales, or all if so requested.
	kept, quotaWarning, err := j.keepJobCounts(existingJob, args.Job, args.PreserveCounts, args.ResetCounts, !gate)
	if err != nil {
		return err
	}
	if err := refusedIfBlocked(checkBlockedVMImages(snap, existingJob, args.Job, args.Rerun)); err != nil {
		return err
	}
	policyWarnings, err := j.enforceSubmitJob(structs.AdmissionOperationRegister, args.PolicyOverride, args.Job.Copy(), admissionUser(args), ns, kept)
	if err != nil {
		return err
	}
	for _, w := range []error{quotaWarning, policyWarnings} {
		if w != nil {
			warnings = append(warnings, w)
			reply.Warnings = helper.MergeMultierrorWarnings(warnings...)
		}
	}

	// Create or Update Consul Configuration Entries defined in the job. For now
	// Nomad only supports Configuration Entries types
	// - "ingress-gateway" for managing Ingress Gateways
	// - "terminating-gateway" for managing Terminating Gateways
	//
	// This is done as a blocking operation that prevents the job from being
	// submitted if the configuration entries cannot be set in Consul.
	//
	// Every job update will re-write the Configuration Entry into Consul.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for ns, entries := range args.Job.ConfigEntries() {
		for service, entry := range entries.Ingress {
			if errCE := j.srv.consulConfigEntries.SetIngressCE(ctx, ns, service, entry); errCE != nil {
				return errCE
			}
		}
		for service, entry := range entries.Terminating {
			if errCE := j.srv.consulConfigEntries.SetTerminatingCE(ctx, ns, service, entry); errCE != nil {
				return errCE
			}
		}
	}

	// Clear the Vault token
	args.Job.VaultToken = ""

	// Clear the Consul token
	args.Job.ConsulToken = ""

	if err := checkRerun(args.Job, args.Rerun); err != nil {
		return err
	}

	// Create a new evaluation
	now := time.Now().UnixNano()
	submittedEval := false
	var eval *structs.Evaluation

	// Set the submit time
	args.Job.SubmitTime = now

	// If the job is periodic or parameterized, we don't create an eval.
	if !(args.Job.IsPeriodic() || args.Job.IsParameterized()) {

		// Initially set the eval priority to that of the job priority. If the
		// user supplied an eval priority override, we subsequently use this.
		evalPriority := args.Job.Priority
		if args.EvalPriority > 0 {
			evalPriority = args.EvalPriority
		}

		eval = &structs.Evaluation{
			ID:          uuid.Generate(),
			Namespace:   args.RequestNamespace(),
			Priority:    evalPriority,
			Type:        args.Job.Type,
			TriggeredBy: structs.EvalTriggerJobRegister,
			JobID:       args.Job.ID,
			Status:      structs.EvalStatusPending,
			CreateTime:  now,
			ModifyTime:  now,
		}
		reply.EvalID = eval.ID
	}

	// Mark the version whose deployment waits for approval (Norca).
	if gate {
		if args.Job.Gated, err = gatedVersion(snap, existingJob, args.Job); err != nil {
			return err
		}
	}

	// Check if the job has changed at all
	specChanged := args.Rerun || existingJob.SpecChanged(args.Job)

	// Whether the version waits for approval (Norca, review finding M14):
	// the new one, or the stored one when nothing changed.
	reply.Gated = args.Job.Gated
	if existingJob != nil && !specChanged {
		reply.Gated = existingJob.Gated
	}

	if existingJob == nil || specChanged {
		// A version that waits for approval must create a deployment that
		// waits (Norca, review finding I3).
		if err := args.Job.CheckGatedVersion(); err != nil {
			return structs.NewErrRPCCoded(http.StatusBadRequest, err.Error())
		}

		if eval != nil {
			args.Eval = eval
			submittedEval = true
		}

		// A registration that keeps the owner mark or the release marks of
		// the stored job without the right a new mark takes is applied only
		// to the job that was read above (Norca).
		ownerMarkPinned := keepsOwnerMark && pinJobOwnerMark(args, existingJob)

		// Commit this update via Raft
		_, index, err := j.srv.raftApply(structs.JobRegisterRequestType, args)
		if err != nil {
			if strings.Contains(err.Error(), RegisterEnforceIndexErrPrefix) {
				if ownerMarkPinned {
					return errJobOwnerMarkStale(args.Job)
				}
				return structs.NewErrRPCCoded(http.StatusConflict, err.Error())
			}
			j.logger.Error("registering job failed", "error", err)
			return err
		}

		// Populate the reply with job information
		reply.JobModifyIndex = index
		reply.Index = index

		if submittedEval {
			reply.EvalCreateIndex = index
		}

	} else {
		reply.JobModifyIndex = existingJob.JobModifyIndex
	}

	if eval == nil {
		// Periodic and parameterized jobs have no evaluation.
		return nil
	}

	if eval != nil && !submittedEval {
		eval.JobModifyIndex = reply.JobModifyIndex
		update := &structs.EvalUpdateRequest{
			Evals:        []*structs.Evaluation{eval},
			WriteRequest: structs.WriteRequest{Region: args.Region},
		}

		// Commit this evaluation via Raft
		// There is a risk of partial failure where the JobRegister succeeds
		// but that the EvalUpdate does not, before 0.12.1
		_, evalIndex, err := j.srv.raftApply(structs.EvalUpdateRequestType, update)
		if err != nil {
			j.logger.Error("eval create failed", "error", err, "rpc_method", "Job.Register")
			return err
		}

		reply.EvalCreateIndex = evalIndex
		reply.Index = evalIndex
	}

	return nil
}

// propagateScalingPolicyIDs propagates scaling policy IDs from existing job
// to updated job, or generates random IDs in new job
func propagateScalingPolicyIDs(old, new *structs.Job) error {

	oldIDs := make(map[string]string)
	if old != nil {
		// use the job-scoped key (includes type, group, and task) to uniquely
		// identify policies in a job
		for _, p := range old.GetScalingPolicies() {
			oldIDs[p.JobKey()] = p.ID
		}
	}

	// ignore any existing ID in the policy, they should be empty
	for _, p := range new.GetScalingPolicies() {
		if id, ok := oldIDs[p.JobKey()]; ok {
			p.ID = id
		} else {
			p.ID = uuid.Generate()
		}
	}

	return nil
}

// getSignalConstraint builds a suitable constraint based on the required
// signals
func getSignalConstraint(signals []string) *structs.Constraint {
	sort.Strings(signals)
	return &structs.Constraint{
		Operand: structs.ConstraintSetContains,
		LTarget: "${attr.os.signals}",
		RTarget: strings.Join(signals, ","),
	}
}

// Summary retrieves the summary of a job.
func (j *Job) Summary(args *structs.JobSummaryRequest, reply *structs.JobSummaryResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.Summary", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job_summary", "get_job_summary"}, time.Now())

	// Check for read-job permissions
	if aclObj, err := j.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityReadJob) {
		return structs.ErrPermissionDenied
	}

	// Setup the blocking query
	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, state *state.StateStore) error {
			// Look for job summary
			out, err := state.JobSummaryByID(ws, args.RequestNamespace(), args.JobID)
			if err != nil {
				return err
			}

			// Setup the output
			reply.JobSummary = out
			if out != nil {
				reply.Index = out.ModifyIndex

				// (Norca) A change that does not move the numbers of the summary can
				// change what is done
				work, index, err := j.srv.batchWork.count(ws, state, args.RequestNamespace(), args.JobID)
				if err != nil {
					return err
				}
				if work != nil {
					reply.JobSummary = out.Copy()
					reply.JobSummary.Work = work
					reply.Index = max(reply.Index, index)
				}
			} else {
				// Use the last index that affected the job_summary table
				index, err := state.Index("job_summary")
				if err != nil {
					return err
				}
				reply.Index = index
			}

			// Set the query response
			j.srv.setQueryMeta(&reply.QueryMeta)
			return nil
		}}
	return j.srv.blockingRPC(&opts)
}

// Validate validates a job.
//
// Must forward to the leader, because only the leader will have a live Vault
// client with which to validate vault tokens.
func (j *Job) Validate(args *structs.JobValidateRequest, reply *structs.JobValidateResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.Validate", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "validate"}, time.Now())

	if args.Job == nil {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "missing job for validation")
	}

	// defensive check; http layer and RPC requester should ensure namespaces are set consistently
	if args.RequestNamespace() != args.Job.Namespace {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "mismatched request namespace in request: %q, %q", args.RequestNamespace(), args.Job.Namespace)
	}

	// Check for read-job permissions, before any work on the job
	aclObj, err := j.srv.ResolveACL(args)
	if err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityReadJob) {
		return structs.ErrPermissionDenied
	}
	if err := checkJobEntries(args.Job); err != nil {
		return err
	}

	job, mutateWarnings, err := j.admissionMutators(args.Job, nil)
	if err != nil {
		return err
	}
	args.Job = job

	// Validate the job and capture any warnings. A scaling policy that the
	// registration would refuse for the rights of the token in another
	// namespace, or for an unknown kind of its custom-object target, is
	// reported with the other errors (Norca).
	validateWarnings, err := j.admissionValidators(args.Job)
	if nsErr := checkScalingNamespaces(aclObj, j.srv.State(), args.Job); nsErr != nil {
		err = multierror.Append(err, nsErr)
	}
	if kindErr := checkScalingObjectKinds(j.srv.State(), args.Job); kindErr != nil {
		err = multierror.Append(err, kindErr)
	}
	switch blockedErr := j.srv.validateBlockedVMImages(args.Job, err == nil); blockedErr.(type) {
	case nil:
	case *blockedVMImageError:
		err = multierror.Append(err, blockedErr)
	default:
		return blockedErr
	}
	if err != nil {
		if merr, ok := err.(*multierror.Error); ok {
			for _, err := range merr.Errors {
				reply.ValidationErrors = append(reply.ValidationErrors, err.Error())
			}
			reply.Error = merr.Error()
		} else {
			reply.ValidationErrors = append(reply.ValidationErrors, err.Error())
			reply.Error = err.Error()
		}
	}

	validateWarnings = append(validateWarnings, mutateWarnings...)

	// Set the warning message
	reply.Warnings = helper.MergeMultierrorWarnings(validateWarnings...)
	reply.DriverConfigValidated = true
	return nil
}

// Revert is used to revert the job to a prior version
func (j *Job) Revert(args *structs.JobRevertRequest, reply *structs.JobRegisterResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.Revert", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "revert"}, time.Now())

	// Check for submit-job permissions
	if aclObj, err := j.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilitySubmitJob) {
		return structs.ErrPermissionDenied
	}

	// Validate the arguments
	if args.JobID == "" {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "missing job ID for revert")
	}

	// Lookup the job by version
	snap, err := j.srv.fsm.State().Snapshot()
	if err != nil {
		return err
	}

	ws := memdb.NewWatchSet()
	cur, err := snap.JobByID(ws, args.RequestNamespace(), args.JobID)
	if err != nil {
		return err
	}
	if cur == nil {
		return structs.NewErrRPCCodedf(http.StatusNotFound, "job %q not found", args.JobID)
	}
	if args.JobVersion == cur.Version {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "can't revert to current version")
	}

	jobV, err := snap.JobByIDAndVersion(ws, args.RequestNamespace(), args.JobID, args.JobVersion)
	if err != nil {
		return err
	}
	if jobV == nil {
		return structs.NewErrRPCCodedf(http.StatusNotFound, "job %q in namespace %q at version %d not found", args.JobID, args.RequestNamespace(), args.JobVersion)
	}

	// The version comes back with its source
	sub, err := snap.JobSubmission(ws, args.RequestNamespace(), args.JobID, args.JobVersion)
	if err != nil {
		return err
	}

	// Build the register request
	revJob := jobV.Copy()
	revJob.VaultToken = args.VaultToken   // use vault token from revert to perform (re)registration
	revJob.ConsulToken = args.ConsulToken // use consul token from revert to perform (re)registration
	reg := &structs.JobRegisterRequest{
		Submission:   sub,
		Job:          revJob,
		WriteRequest: args.WriteRequest,
	}

	// If the request is enforcing the existing version do a check.
	if args.EnforcePriorVersion != nil {
		if cur.Version != *args.EnforcePriorVersion {
			return structs.NewErrRPCCodedf(http.StatusConflict, "Current job has version %d; enforcing version %d", cur.Version, *args.EnforcePriorVersion)
		}

		reg.EnforceIndex = true
		reg.JobModifyIndex = cur.JobModifyIndex
	}

	// Register the version; a revert is not gated, the command is itself
	// the operator's decision.
	return j.register(reg, reply, false)
}

// Stable is used to mark the job version as stable
func (j *Job) Stable(args *structs.JobStabilityRequest, reply *structs.JobStabilityResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.Stable", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "stable"}, time.Now())

	// Check for read-job permissions
	aclObj, err := j.srv.ResolveACL(args)
	if err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilitySubmitJob) {
		return structs.ErrPermissionDenied
	}

	// Validate the arguments
	if args.JobID == "" {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "missing job ID for marking job as stable")
	}

	// Lookup the job by version
	snap, err := j.srv.fsm.State().Snapshot()
	if err != nil {
		return err
	}

	// The stability flags choose the version an automatic revert registers
	// (Norca, JOG-17).
	mark := &stabilityMark{version: args.JobVersion, stable: args.Stable}
	if err := j.srv.steerRevertBoundPolicies(snap, aclObj, args.GetIdentity(), args.RequestNamespace(), args.JobID,
		mark, stabilityReverts(snap)); err != nil {
		return err
	}

	ws := memdb.NewWatchSet()
	jobV, err := snap.JobByIDAndVersion(ws, args.RequestNamespace(), args.JobID, args.JobVersion)
	if err != nil {
		return err
	}
	if jobV == nil {
		return structs.NewErrRPCCodedf(http.StatusNotFound, "job %q in namespace %q at version %d not found", args.JobID, args.RequestNamespace(), args.JobVersion)
	}

	// (Norca) A version that waits for approval becomes stable only by its
	// approved deployment (re-review finding I2).
	if args.Stable && jobV.Gated {
		return structs.NewErrRPCCoded(http.StatusBadRequest, fmt.Sprintf(
			"version %d of job %q waits for approval: approve its deployment with \"norca deployment run\"; it becomes stable when the deployment succeeds",
			args.JobVersion, args.JobID))
	}

	// Commit this stability request via Raft
	_, modifyIndex, err := j.srv.raftApply(structs.JobStabilityRequestType, args)
	if err != nil {
		j.logger.Error("submitting job stability request failed", "error", err)
		return err
	}

	// Setup the reply
	reply.Index = modifyIndex
	return nil
}

// Evaluate is used to force a job for re-evaluation
func (j *Job) Evaluate(args *structs.JobEvaluateRequest, reply *structs.JobRegisterResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.Evaluate", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "evaluate"}, time.Now())

	// Check for submit-job permissions
	if aclObj, err := j.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilitySubmitJob) {
		return structs.ErrPermissionDenied
	}

	// Validate the arguments
	if args.JobID == "" {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "missing job ID for evaluation")
	}

	// Lookup the job
	snap, err := j.srv.fsm.State().Snapshot()
	if err != nil {
		return err
	}
	ws := memdb.NewWatchSet()
	job, err := snap.JobByID(ws, args.RequestNamespace(), args.JobID)
	if err != nil {
		return err
	}
	if job == nil {
		return structs.NewErrRPCCoded(http.StatusNotFound, "job not found")
	}

	if job.IsPeriodic() {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "can't evaluate periodic job")
	} else if job.IsParameterized() {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "can't evaluate parameterized job")
	}

	forceRescheduleAllocs := make(map[string]*structs.DesiredTransition)

	if args.EvalOptions.ForceReschedule {
		// Find any failed allocs that could be force rescheduled
		allocs, err := snap.AllocsByJob(ws, args.RequestNamespace(), args.JobID, false)
		if err != nil {
			return err
		}

		for _, alloc := range allocs {
			taskGroup := job.LookupTaskGroup(alloc.TaskGroup)
			// Forcing rescheduling is only allowed if task group has rescheduling enabled
			if taskGroup == nil || !taskGroup.ReschedulePolicy.Enabled() {
				continue
			}

			if alloc.ClientStatus != structs.AllocClientStatusFailed || alloc.DesiredTransition.ShouldForceReschedule() {
				continue
			}

			// (Norca) It may name a replacement from the time when its client
			// was away.
			var next *structs.Allocation
			if alloc.NextAllocation != "" {
				if next, err = snap.AllocByID(ws, alloc.NextAllocation); err != nil {
					return err
				}
			}
			if !alloc.IsReplaced(next) {
				forceRescheduleAllocs[alloc.ID] = allowForceRescheduleTransition
			}
		}

		// (Norca) And those that were interrupted or failed for good, whose work is
		// done again only when one asks for it, also when rescheduling is not enabled
		for _, id := range heldAllocs(job, allocs) {
			forceRescheduleAllocs[id] = allowForceRescheduleTransition
		}
	}

	// Create a new evaluation
	now := time.Now().UnixNano()
	eval := &structs.Evaluation{
		ID:             uuid.Generate(),
		Namespace:      args.RequestNamespace(),
		Priority:       job.Priority,
		Type:           job.Type,
		TriggeredBy:    structs.EvalTriggerJobRegister,
		JobID:          job.ID,
		JobModifyIndex: job.ModifyIndex,
		Status:         structs.EvalStatusPending,
		CreateTime:     now,
		ModifyTime:     now,
	}

	// Create a AllocUpdateDesiredTransitionRequest request with the eval and any forced rescheduled allocs
	updateTransitionReq := &structs.AllocUpdateDesiredTransitionRequest{
		Allocs: forceRescheduleAllocs,
		Evals:  []*structs.Evaluation{eval},
	}
	_, evalIndex, err := j.srv.raftApply(structs.AllocUpdateDesiredTransitionRequestType, updateTransitionReq)

	if err != nil {
		j.logger.Error("eval create failed", "error", err, "rpc_method", "Job.Evaluate")
		return err
	}

	// Setup the reply
	reply.EvalID = eval.ID
	reply.EvalCreateIndex = evalIndex
	reply.JobModifyIndex = job.ModifyIndex
	reply.Index = evalIndex
	return nil
}

// heldAllocs returns the IDs of the allocations of a batch job whose work was interrupted or
// failed, and is not done again (structs.SettleBatch).
func heldAllocs(job *structs.Job, allocs []*structs.Allocation) []string {
	var held []string
	if job.Stopped() {
		return nil
	}
	for _, work := range structs.SettleGroups(job, allocs) {
		held = slices.AppendSeq(held, maps.Keys(work.Held()))
	}
	return held
}

// Deregister is used to remove a job the cluster.
func (j *Job) Deregister(args *structs.JobDeregisterRequest, reply *structs.JobDeregisterResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.Deregister", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "deregister"}, time.Now())

	// Check for submit-job permissions
	aclObj, err := j.srv.ResolveACL(args)
	if err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilitySubmitJob) {
		return structs.ErrPermissionDenied
	}

	// Validate the arguments
	if args.JobID == "" {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "missing job ID for deregistering")
	}

	// Lookup the job
	snap, err := j.srv.fsm.State().Snapshot()
	if err != nil {
		return err
	}
	ws := memdb.NewWatchSet()
	job, err := snap.JobByID(ws, args.RequestNamespace(), args.JobID)
	if err != nil {
		return err
	}
	if job == nil {
		return nil
	}
	if err := checkManagedJob(aclObj, args, job); err != nil {
		return err
	}

	var eval *structs.Evaluation

	// The job priority / type is strange for this, since it's not a high
	// priority even if the job was.
	now := time.Now().UnixNano()

	// If the job is periodic or parameterized, we don't create an eval.
	if !(job.IsPeriodic() || job.IsParameterized()) {

		// The evaluation priority is determined by several factors. It
		// defaults to the job default priority and is overridden by the
		// priority set on the job specification.
		//
		// If the user supplied an eval priority override, we subsequently
		// use this.
		priority := structs.JobDefaultPriority
		if job.Priority > 0 {
			priority = job.Priority
		}
		if args.EvalPriority > 0 {
			priority = args.EvalPriority
		}

		eval = &structs.Evaluation{
			ID:          uuid.Generate(),
			Namespace:   args.RequestNamespace(),
			Priority:    priority,
			Type:        structs.JobTypeService,
			TriggeredBy: structs.EvalTriggerJobDeregister,
			JobID:       args.JobID,
			Status:      structs.EvalStatusPending,
			CreateTime:  now,
			ModifyTime:  now,
		}
		reply.EvalID = eval.ID
	}

	args.SubmitTime = now
	args.Eval = eval

	// Commit the job update via Raft
	_, index, err := j.srv.raftApply(structs.JobDeregisterRequestType, args)
	if err != nil {
		j.logger.Error("deregister failed", "error", err)
		return err
	}

	// Populate the reply with job information
	reply.JobModifyIndex = index
	reply.EvalCreateIndex = index
	reply.Index = index

	return nil
}

// BatchDeregister is used to remove a set of jobs from the cluster.
func (j *Job) BatchDeregister(args *structs.JobBatchDeregisterRequest, reply *structs.JobBatchDeregisterResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.BatchDeregister", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "batch_deregister"}, time.Now())

	// Resolve the ACL token
	aclObj, err := j.srv.ResolveACL(args)
	if err != nil {
		return err
	}

	// Validate the arguments
	if len(args.Jobs) == 0 {
		return fmt.Errorf("given no jobs to deregister")
	}
	if len(args.Evals) != 0 {
		return fmt.Errorf("evaluations should not be populated")
	}

	// Loop through checking for permissions
	for jobNS := range args.Jobs {
		// Check for submit-job permissions
		if aclObj != nil && !aclObj.AllowNsOp(jobNS.Namespace, acl.NamespaceCapabilitySubmitJob) {
			return structs.ErrPermissionDenied
		}
	}

	// Grab a snapshot
	snap, err := j.srv.fsm.State().Snapshot()
	if err != nil {
		return err
	}

	// Loop through to create evals
	for jobNS, options := range args.Jobs {
		if options == nil {
			return fmt.Errorf("no deregister options provided for %v", jobNS)
		}

		job, err := snap.JobByID(nil, jobNS.Namespace, jobNS.ID)
		if err != nil {
			return err
		}
		if err := checkManagedJob(aclObj, args, job); err != nil {
			return err
		}

		// If the job is periodic or parameterized, we don't create an eval.
		if job != nil && (job.IsPeriodic() || job.IsParameterized()) {
			continue
		}

		priority := j.srv.config.JobDefaultPriority
		jtype := structs.JobTypeService
		if job != nil {
			priority = job.Priority
			jtype = job.Type
		}

		// Create a new evaluation
		now := time.Now().UnixNano()
		eval := &structs.Evaluation{
			ID:          uuid.Generate(),
			Namespace:   jobNS.Namespace,
			Priority:    priority,
			Type:        jtype,
			TriggeredBy: structs.EvalTriggerJobDeregister,
			JobID:       jobNS.ID,
			Status:      structs.EvalStatusPending,
			CreateTime:  now,
			ModifyTime:  now,
		}
		args.Evals = append(args.Evals, eval)
	}

	args.SubmitTime = time.Now().UnixNano()

	// Commit this update via Raft
	_, index, err := j.srv.raftApply(structs.JobBatchDeregisterRequestType, args)
	if err != nil {
		j.logger.Error("batch deregister failed", "error", err)
		return err
	}

	reply.Index = index
	return nil
}

// Scale is used to modify one of the scaling targets in the job
func (j *Job) Scale(args *structs.JobScaleRequest, reply *structs.JobRegisterResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.Scale", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "scale"}, time.Now())

	namespace := args.RequestNamespace()

	// Authorize request
	aclObj, err := j.srv.ResolveACL(args)
	if err != nil {
		return err
	}

	if aclObj != nil {
		hasScaleJob := aclObj.AllowNsOp(namespace, acl.NamespaceCapabilityScaleJob)
		hasSubmitJob := aclObj.AllowNsOp(namespace, acl.NamespaceCapabilitySubmitJob)
		if !(hasScaleJob || hasSubmitJob) {
			return structs.ErrPermissionDenied
		}
	}

	if ok, err := registrationsAreAllowed(aclObj, j.srv.State()); !ok || err != nil {
		j.logger.Warn("job scaling is currently disabled for non-management ACL")
		return structs.ErrJobRegistrationDisabled
	}

	// Validate args
	err = args.Validate()
	if err != nil {
		return err
	}

	// Whether the request is the built-in autoscaler's own is decided by
	// its identity. The meta that marks its events is recorded for it only:
	// the autoscaler reads it back from the scaling events.
	byAutoscaler := j.srv.isAutoscalerRequest(args)
	if err := checkAutoscalerMeta(byAutoscaler, args.Meta); err != nil {
		return err
	}

	// Find job
	snap, err := j.srv.fsm.State().Snapshot()
	if err != nil {
		return err
	}

	ws := memdb.NewWatchSet()
	job, err := snap.JobByID(ws, namespace, args.JobID)
	if err != nil {
		j.logger.Error("unable to lookup job", "error", err)
		return err
	}

	// Perform validation on the job to ensure we have something that can
	// actually be scaled. This logic can only exist here, as we need access
	// to the job object.
	if job == nil {
		return structs.NewErrRPCCoded(404, fmt.Sprintf("job %q not found", args.JobID))
	}
	if job.Type == structs.JobTypeSystem {
		return structs.NewErrRPCCoded(http.StatusBadRequest, `cannot scale jobs of type "system"`)
	}

	// Since job is going to be mutated we must copy it since state store methods
	// return a shared pointer.
	stored := job
	job = job.Copy()

	// Find target group in job TaskGroups
	groupName := args.Target[structs.ScalingTargetGroup]
	var group *structs.TaskGroup
	for _, tg := range job.TaskGroups {
		if tg.Name == groupName {
			group = tg
			break
		}
	}

	if group == nil {
		return structs.NewErrRPCCoded(400,
			fmt.Sprintf("task group %q specified for scaling does not exist in job", groupName))
	}

	// A managed job can be scaled by others only in groups with their own
	// scaling block, whose count belongs to the autoscaler.
	if args.Count != nil && group.Scaling == nil {
		if err := checkManagedJob(aclObj, args, job); err != nil {
			return err
		}
	}

	now := time.Now().UnixNano()
	prevCount := int64(group.Count)

	event := &structs.ScalingEventRequest{
		Namespace: job.Namespace,
		JobID:     job.ID,
		TaskGroup: groupName,
		ScalingEvent: &structs.ScalingEvent{
			Time:          now,
			PreviousCount: prevCount,
			Count:         args.Count,
			Message:       args.Message,
			Error:         args.Error,
			Meta:          args.Meta,
		},
	}

	if args.Count != nil {
		// The count was decided on another one, which was replaced since: the
		// decision is not written over it.
		if args.PreviousCount != nil && *args.PreviousCount != prevCount {
			return structs.NewErrRPCCoded(http.StatusConflict,
				fmt.Sprintf("the count of group %q changed from %d to %d since the scaling was decided",
					groupName, *args.PreviousCount, prevCount))
		}

		// Further validation for count-based scaling event
		if group.Scaling != nil {
			if *args.Count < group.Scaling.Min {
				return structs.NewErrRPCCoded(400,
					fmt.Sprintf("group count was less than scaling policy minimum: %d < %d",
						*args.Count, group.Scaling.Min))
			}
			if group.Scaling.Max < *args.Count {
				return structs.NewErrRPCCoded(400,
					fmt.Sprintf("group count was greater than scaling policy maximum: %d > %d",
						*args.Count, group.Scaling.Max))
			}
		}

		// A change that is not the policy's own is made, with a warning.
		reply.Warnings = handMadeScalingWarning(group, args, byAutoscaler, j.srv.autoscalerDefaultEngine())

		// Update group count
		group.Count = int(*args.Count)
		job.SubmitTime = now

		// Block scaling event if there's an active deployment
		deployment, err := snap.LatestDeploymentByJobID(ws, namespace, args.JobID)
		if err != nil {
			j.logger.Error("unable to lookup latest deployment", "error", err)
			return err
		}

		isOwn := isAutoscalerScaling(group, byAutoscaler, j.srv.autoscalerDefaultEngine())
		if scaleBlockedByDeployment(deployment, job, group, prevCount, *args.Count, isOwn) {
			if deployment.WaitsForApproval() {
				return structs.NewErrRPCCoded(400, "job scaling blocked due to active deployment: the deployment waits for approval")
			}
			return structs.NewErrRPCCoded(400, "job scaling blocked due to active deployment")
		}
		// (Norca) The version waits for approval also before its pending
		// deployment exists, until its evaluation ran (review finding
		// M12). A version that then has nothing to hold (count 0 and
		// nothing running) may be scaled, and keeps its mark: the scale
		// up waits for approval (re-review finding N1).
		if job.Gated {
			pending, err := gatedEvalPending(snap, job)
			if err != nil {
				return err
			}
			if pending {
				return structs.NewErrRPCCoded(400, "job scaling blocked due to active deployment: the job version waits for approval")
			}
		}

		// A request for the count the group already has changes nothing: the
		// job is not registered again and no evaluation is created. The
		// scaling events are also a log, so the event is still recorded when
		// the caller sent a message.
		if *args.Count == prevCount {
			reply.JobModifyIndex = job.ModifyIndex
			if args.Message == "" {
				reply.Index = job.ModifyIndex
				j.srv.setQueryMeta(&reply.QueryMeta)
				return nil
			}
		} else {
			// A scale that starts a deployment of a version with
			// auto_revert lets its failure register the latest stable
			// version again: it steers the revert, so it runs the guard
			// of the other steering requests, the policies bound to the
			// job and the rights of that version. The built-in
			// autoscaler is not checked: it scales with the server's own
			// identity, for a policy checked when its version was
			// registered.
			if !byAutoscaler {
				starts, err := scaleStartsRevertingDeployment(snap, job, groupName, *args.Count)
				if err != nil {
					return err
				}
				if starts {
					if err := j.srv.steerRevertBoundPolicies(snap, aclObj, args.GetIdentity(),
						job.Namespace, job.ID, nil, nil); err != nil {
						return err
					}
				}
			}

			if err := refusedIfBlocked(checkBlockedVMImages(snap, stored, job, false)); err != nil {
				return err
			}

			// The new count is a change of the job like a registration
			// of it: the admission policies, the validating webhooks
			// and the quota decide on it too.
			admissionWarnings, err := j.admitScaledJob(args, job, groupName, prevCount)
			if err != nil {
				return err
			}
			if err := j.registerScaledJob(args, job, groupName, now, reply, event); err != nil {
				return err
			}
			// The event was written with the count (review finding
			// ASC-9).
			event = nil
			if admissionWarnings != nil {
				warnings := []error{admissionWarnings}
				if reply.Warnings != "" {
					warnings = []error{errors.New(reply.Warnings), admissionWarnings}
				}
				reply.Warnings = helper.MergeMultierrorWarnings(warnings...)
			}
		}
	} else {
		reply.JobModifyIndex = job.ModifyIndex
	}

	if event != nil {
		_, eventIndex, err := j.srv.raftApply(structs.ScalingEventRegisterRequestType, event)
		if err != nil {
			j.logger.Error("scaling event create failed", "error", err)
			return err
		}
		reply.Index = eventIndex
	} else {
		reply.Index = reply.JobModifyIndex
	}

	j.srv.setQueryMeta(&reply.QueryMeta)

	return nil
}

// registerScaledJob commits the new count of a group of the job, the
// evaluation that makes the scheduler act on it (none for periodic and
// parameterized jobs) and the scaling event, in one Raft message (review
// finding ASC-9: they were three, and a failure between them left a count
// without its evaluation or its event). The count is set on the stored job:
// scaling is not a new version of the job (state.ScaleJob).
//
// The scaling holds for the job it was checked on: the bounds of the policy,
// the deployment and the previous count of the event were read from the
// snapshot. A job registered or scaled since is refused with 409, and the
// caller scales again on what is stored then (review finding ASC-8).
func (j *Job) registerScaledJob(args *structs.JobScaleRequest, job *structs.Job, group string, now int64,
	reply *structs.JobRegisterResponse, event *structs.ScalingEventRequest) error {

	var eval *structs.Evaluation
	if !(job.IsPeriodic() || job.IsParameterized()) {
		eval = &structs.Evaluation{
			ID:          uuid.Generate(),
			Namespace:   job.Namespace,
			Priority:    job.Priority, // Safe as nil check performed above.
			Type:        job.Type,
			TriggeredBy: structs.EvalTriggerScaling,
			JobID:       args.JobID,
			Status:      structs.EvalStatusPending,
			CreateTime:  now,
			ModifyTime:  now,
		}
		event.ScalingEvent.EvalID = &eval.ID
	}

	_, index, err := j.srv.raftApply(
		structs.JobRegisterRequestType,
		structs.JobRegisterRequest{
			Job:            job,
			ScaleGroup:     group,
			EnforceIndex:   true,
			JobModifyIndex: job.JobModifyIndex,
			Eval:           eval,
			ScalingEvent:   event,
			PolicyOverride: args.PolicyOverride,
			WriteRequest:   args.WriteRequest,
		},
	)
	if err != nil {
		if strings.HasPrefix(err.Error(), RegisterEnforceIndexErrPrefix) {
			return structs.NewErrRPCCoded(http.StatusConflict,
				fmt.Sprintf("job %q changed while it was scaled; scale it again: %v", job.ID, err))
		}
		j.logger.Error("job register for scale failed", "error", err)
		return err
	}
	reply.JobModifyIndex = index
	if eval != nil {
		reply.EvalID = eval.ID
		reply.EvalCreateIndex = index
	}
	return nil
}

func (j *Job) GetJobSubmission(args *structs.JobSubmissionRequest, reply *structs.JobSubmissionResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.GetJobSubmission", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job_submission", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "get_job_submission"}, time.Now())

	// Check for read-job permissions
	if aclObj, err := j.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityReadJob) {
		return structs.ErrPermissionDenied
	}

	// Setup the blocking query
	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, state *state.StateStore) error {
			// Look for the submission
			out, err := state.JobSubmission(ws, args.RequestNamespace(), args.JobID, args.Version)
			if err != nil {
				return err
			}

			// Setup the output
			reply.Submission = out
			if out != nil {
				// associate with the index of the job this submission originates from
				reply.Index = out.JobModifyIndex
			} else {
				// if there is no submission context, associate with no index
				reply.Index = 0
			}

			// Set the query response
			j.srv.setQueryMeta(&reply.QueryMeta)
			return nil
		}}
	return j.srv.blockingRPC(&opts)
}

// GetJob is used to request information about a specific job
func (j *Job) GetJob(args *structs.JobSpecificRequest,
	reply *structs.SingleJobResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.GetJob", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "get_job"}, time.Now())

	// Check for read-job permissions
	if aclObj, err := j.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityReadJob) {
		return structs.ErrPermissionDenied
	}

	// Setup the blocking query
	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, state *state.StateStore) error {
			// Look for the job
			out, err := state.JobByID(ws, args.RequestNamespace(), args.JobID)
			if err != nil {
				return err
			}

			// Setup the output
			reply.Job = out
			if out != nil {
				reply.Index = out.ModifyIndex
			} else {
				// Use the last index that affected the nodes table
				index, err := state.Index("jobs")
				if err != nil {
					return err
				}
				reply.Index = index
			}

			// Set the query response
			j.srv.setQueryMeta(&reply.QueryMeta)
			return nil
		}}
	return j.srv.blockingRPC(&opts)
}

// GetJobVersions is used to retrieve all tracked versions of a job.
func (j *Job) GetJobVersions(args *structs.JobVersionsRequest,
	reply *structs.JobVersionsResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.GetJobVersions", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "get_job_versions"}, time.Now())

	// Check for read-job permissions
	if aclObj, err := j.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityReadJob) {
		return structs.ErrPermissionDenied
	}

	// Setup the blocking query
	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, state *state.StateStore) error {
			// Look for the job
			out, err := state.JobVersionsByID(ws, args.RequestNamespace(), args.JobID)
			if err != nil {
				return err
			}

			// Setup the output
			reply.Versions = out
			if len(out) != 0 {
				reply.Index = out[0].ModifyIndex

				// Compute the diffs
				if args.Diffs {
					for i := 0; i < len(out)-1; i++ {
						old, new := out[i+1], out[i]
						d, err := old.Diff(new, true)
						if err != nil {
							return fmt.Errorf("failed to create job diff: %v", err)
						}
						reply.Diffs = append(reply.Diffs, d)
					}
				}
			} else {
				// Use the last index that affected the nodes table
				index, err := state.Index("job_version")
				if err != nil {
					return err
				}
				reply.Index = index
			}

			// Set the query response
			j.srv.setQueryMeta(&reply.QueryMeta)
			return nil
		}}
	return j.srv.blockingRPC(&opts)
}

// allowedNSes returns a set (as map of ns->true) of the namespaces a token has access to.
// Returns `nil` set if the token has access to all namespaces
// and ErrPermissionDenied if the token has no capabilities on any namespace.
func allowedNSes(aclObj *acl.ACL, state *state.StateStore, allow func(ns string) bool) (map[string]bool, error) {
	if aclObj == nil || aclObj.IsManagement() {
		return nil, nil
	}

	// namespaces
	nses, err := state.NamespaceNames()
	if err != nil {
		return nil, err
	}

	r := make(map[string]bool, len(nses))

	for _, ns := range nses {
		if allow(ns) {
			r[ns] = true
		}
	}

	if len(r) == 0 {
		return nil, structs.ErrPermissionDenied
	}

	return r, nil
}

// registrationsAreAllowed checks that the scheduler is not in
// RejectJobRegistration mode for load-shedding.
func registrationsAreAllowed(aclObj *acl.ACL, state *state.StateStore) (bool, error) {
	_, cfg, err := state.SchedulerConfig()
	if err != nil {
		return false, err
	}
	if cfg != nil && !cfg.RejectJobRegistration {
		return true, nil
	}
	if aclObj != nil && aclObj.IsManagement() {
		return true, nil
	}
	return false, nil
}

// List is used to list the jobs registered in the system
func (j *Job) List(args *structs.JobListRequest, reply *structs.JobListResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.List", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricList, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "list"}, time.Now())

	namespace := args.RequestNamespace()

	// Check for list-job permissions
	aclObj, err := j.srv.ResolveACL(args)
	if err != nil {
		return err
	}
	if !aclObj.AllowNsOp(namespace, acl.NamespaceCapabilityListJobs) {
		return structs.ErrPermissionDenied
	}
	allow := aclObj.AllowNsOpFunc(acl.NamespaceCapabilityListJobs)

	// Setup the blocking query
	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, state *state.StateStore) error {
			// Capture all the jobs
			var err error
			var iter memdb.ResultIterator

			// Get the namespaces the user is allowed to access.
			allowableNamespaces, err := allowedNSes(aclObj, state, allow)
			if err == structs.ErrPermissionDenied {
				// return empty jobs if token isn't authorized for any
				// namespace, matching other endpoints
				reply.Jobs = make([]*structs.JobListStub, 0)
			} else if err != nil {
				return err
			} else {
				if prefix := args.QueryOptions.Prefix; prefix != "" {
					iter, err = state.JobsByIDPrefix(ws, namespace, prefix)
				} else if namespace != structs.AllNamespacesSentinel {
					iter, err = state.JobsByNamespace(ws, namespace)
				} else {
					iter, err = state.Jobs(ws)
				}
				if err != nil {
					return err
				}

				tokenizer := paginator.NewStructsTokenizer(
					iter,
					paginator.StructsTokenizerOptions{
						WithNamespace: true,
						WithID:        true,
					},
				)
				filters := []paginator.Filter{
					paginator.NamespaceFilter{
						AllowableNamespaces: allowableNamespaces,
					},
				}

				var jobs []*structs.JobListStub
				paginator, err := paginator.NewPaginator(iter, tokenizer, filters, args.QueryOptions,
					func(raw interface{}) error {
						job := raw.(*structs.Job)
						summary, err := state.JobSummaryByID(ws, job.Namespace, job.ID)
						if err != nil || summary == nil {
							return fmt.Errorf("unable to look up summary for job: %v", job.ID)
						}
						jobs = append(jobs, job.Stub(summary, args.Fields))
						return nil
					})
				if err != nil {
					return structs.NewErrRPCCodedf(
						http.StatusBadRequest, "failed to create result paginator: %v", err)
				}

				nextToken, err := paginator.Page()
				if err != nil {
					return structs.NewErrRPCCodedf(
						http.StatusBadRequest, "failed to read result page: %v", err)
				}

				reply.QueryMeta.NextToken = nextToken
				reply.Jobs = jobs
			}

			// Use the last index that affected the jobs table or summary
			jindex, err := state.Index("jobs")
			if err != nil {
				return err
			}
			sindex, err := state.Index("job_summary")
			if err != nil {
				return err
			}
			reply.Index = max(jindex, sindex)

			// Set the query response
			j.srv.setQueryMeta(&reply.QueryMeta)
			return nil
		}}
	return j.srv.blockingRPC(&opts)
}

// Allocations is used to list the allocations for a job
func (j *Job) Allocations(args *structs.JobSpecificRequest,
	reply *structs.JobAllocationsResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.Allocations", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricList, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "allocations"}, time.Now())

	// Check for read-job permissions
	if aclObj, err := j.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityReadJob) {
		return structs.ErrPermissionDenied
	}

	// Ensure JobID is set otherwise everything works and never returns
	// allocations which can hide bugs in request code.
	if args.JobID == "" {
		return fmt.Errorf("missing job ID")
	}

	// Setup the blocking query
	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, state *state.StateStore) error {
			// Capture the allocations
			allocs, err := state.AllocsByJob(ws, args.RequestNamespace(), args.JobID, args.All)
			if err != nil {
				return err
			}

			// Convert to stubs
			if len(allocs) > 0 {
				reply.Allocations = make([]*structs.AllocListStub, 0, len(allocs))
				for _, alloc := range allocs {
					reply.Allocations = append(reply.Allocations, alloc.Stub(nil))
				}
			}

			// Use the last index that affected the allocs table
			index, err := state.Index("allocs")
			if err != nil {
				return err
			}
			reply.Index = index

			// Set the query response
			j.srv.setQueryMeta(&reply.QueryMeta)
			return nil

		}}
	return j.srv.blockingRPC(&opts)
}

// Evaluations is used to list the evaluations for a job
func (j *Job) Evaluations(args *structs.JobSpecificRequest,
	reply *structs.JobEvaluationsResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.Evaluations", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricList, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "evaluations"}, time.Now())

	// Check for read-job permissions
	if aclObj, err := j.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityReadJob) {
		return structs.ErrPermissionDenied
	}

	// Setup the blocking query
	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, state *state.StateStore) error {
			// Capture the evals
			var err error
			reply.Evaluations, err = state.EvalsByJob(ws, args.RequestNamespace(), args.JobID)
			if err != nil {
				return err
			}

			// Use the last index that affected the evals table
			index, err := state.Index("evals")
			if err != nil {
				return err
			}
			reply.Index = index

			// Set the query response
			j.srv.setQueryMeta(&reply.QueryMeta)
			return nil
		}}

	return j.srv.blockingRPC(&opts)
}

// Deployments is used to list the deployments for a job
func (j *Job) Deployments(args *structs.JobSpecificRequest,
	reply *structs.DeploymentListResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.Deployments", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricList, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "deployments"}, time.Now())

	// Check for read-job permissions
	if aclObj, err := j.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityReadJob) {
		return structs.ErrPermissionDenied
	}

	// Setup the blocking query
	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, state *state.StateStore) error {
			// Capture the deployments
			deploys, err := state.DeploymentsByJobID(ws, args.RequestNamespace(), args.JobID, args.All)
			if err != nil {
				return err
			}

			// Use the last index that affected the deployment table
			index, err := state.Index("deployment")
			if err != nil {
				return err
			}
			reply.Index = index
			reply.Deployments = deploys

			// Set the query response
			j.srv.setQueryMeta(&reply.QueryMeta)
			return nil

		}}
	return j.srv.blockingRPC(&opts)
}

// LatestDeployment is used to retrieve the latest deployment for a job
func (j *Job) LatestDeployment(args *structs.JobSpecificRequest,
	reply *structs.SingleDeploymentResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.LatestDeployment", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "latest_deployment"}, time.Now())

	// Check for read-job permissions
	if aclObj, err := j.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityReadJob) {
		return structs.ErrPermissionDenied
	}

	// Setup the blocking query
	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, state *state.StateStore) error {
			// Capture the deployments
			deploys, err := state.DeploymentsByJobID(ws, args.RequestNamespace(), args.JobID, args.All)
			if err != nil {
				return err
			}

			// Use the last index that affected the deployment table
			index, err := state.Index("deployment")
			if err != nil {
				return err
			}
			reply.Index = index
			if len(deploys) > 0 {
				sort.Slice(deploys, func(i, j int) bool {
					return deploys[i].CreateIndex > deploys[j].CreateIndex
				})
				reply.Deployment = deploys[0]
			}

			// Set the query response
			j.srv.setQueryMeta(&reply.QueryMeta)
			return nil

		}}
	return j.srv.blockingRPC(&opts)
}

// Plan is used to cause a dry-run evaluation of the Job and return the results
// with a potential diff containing annotations.
func (j *Job) Plan(args *structs.JobPlanRequest, reply *structs.JobPlanResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	// With DryRunCapacity the server that receives the plan runs it on its
	// own state (Norca).
	local := args.DryRunCapacity && !args.IsForwarded() && args.RequestRegion() == j.srv.config.Region
	if !local {
		if done, err := j.srv.forward("Job.Plan", args, args, reply); done {
			return err
		}
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "plan"}, time.Now())
	return j.plan(args, reply)
}

// plan runs the plan of a job on this server's state.
func (j *Job) plan(args *structs.JobPlanRequest, reply *structs.JobPlanResponse) error {
	return j.planJob(args, reply, false)
}

// planJob runs the plan of a job on this server's state. With diffOnly it
// stops at the diff of the job, before the scheduler: the job is prepared as
// for a plan (admission controllers and policies, kept counts, scaling
// policy IDs) and compared with the stored one. It is not an RPC: the
// release dry run uses it for a caller that may read the job but not submit
// it (releaseOp.plan), so it needs read-job instead of submit-job and
// answers no placements, which would tell about the nodes.
func (j *Job) planJob(args *structs.JobPlanRequest, reply *structs.JobPlanResponse, diffOnly bool) error {
	// Validate the arguments
	if args.Job == nil {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "Job required for plan")
	}

	// The checks below are made for the namespace of the request, the
	// admission controllers and the plan work on that of the job: they must
	// be the same, as for a registration.
	if args.RequestNamespace() != args.Job.Namespace {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "mismatched request namespace in request: %q, %q", args.RequestNamespace(), args.Job.Namespace)
	}

	// The rights that depend on the job are checked below, when it is
	// complete.
	capability := acl.NamespaceCapabilitySubmitJob
	if diffOnly {
		capability = acl.NamespaceCapabilityReadJob
	}
	if err := j.checkJobCaller(args, args.RequestNamespace(), capability); err != nil {
		return err
	}
	if err := checkJobEntries(args.Job); err != nil {
		return err
	}

	if err := j.keepJobParent(args.RequestNamespace(), args.Job); err != nil {
		return err
	}

	// Run admission controllers
	job, warnings, err := j.admissionControllers(args.Job, &admissionRequest{
		operation: structs.AdmissionOperationPlan, args: args})
	if err != nil {
		return err
	}
	args.Job = job

	// Set the warning message
	reply.Warnings = helper.MergeMultierrorWarnings(warnings...)

	// Check job submission permissions, which we assume is the same for plan
	if aclObj, err := j.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil && diffOnly {
		if !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityReadJob) {
			return structs.ErrPermissionDenied
		}
	} else if aclObj != nil {
		if !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilitySubmitJob) {
			return structs.ErrPermissionDenied
		}
		if !allowAllocAffinityNamespaces(aclObj, args.Job) {
			return structs.ErrPermissionDenied
		}
		if err := checkSecretAccessGrants(aclObj, args.Job); err != nil {
			return err
		}
		if err := checkScalingNamespaces(aclObj, j.srv.State(), args.Job); err != nil {
			return codedScalingNamespaceError(err)
		}
	}

	// The plan refuses a custom-object target of an unknown kind, as the
	// registration does (Norca)
	if err := checkScalingObjectKinds(j.srv.State(), args.Job); err != nil {
		return codedScalingKindError(err)
	}

	// Acquire a snapshot of the state
	snap, err := j.srv.fsm.State().Snapshot()
	if err != nil {
		return err
	}

	ns, err := snap.NamespaceByName(nil, args.RequestNamespace())
	if err != nil {
		return err
	}

	// Get the original job
	ws := memdb.NewWatchSet()
	oldJob, err := snap.JobByID(ws, args.RequestNamespace(), args.Job.ID)
	if err != nil {
		return err
	}

	// The counts as Job.Register would store them.
	kept, quotaWarning, err := j.keepJobCounts(oldJob, args.Job, args.PreserveCounts, args.ResetCounts, false)
	if err != nil {
		return err
	}
	if err := refusedIfBlocked(checkBlockedVMImages(snap, oldJob, args.Job, args.Rerun)); err != nil {
		return err
	}

	// Enforce the admission policies; PolicyOverride is ignored
	policyWarnings, err := j.enforceSubmitJob(structs.AdmissionOperationPlan, args.PolicyOverride, args.Job, admissionUser(args), ns, kept)
	if err != nil {
		return err
	}
	for _, w := range []error{quotaWarning, policyWarnings} {
		if w != nil {
			warnings = append(warnings, w)
			reply.Warnings = helper.MergeMultierrorWarnings(warnings...)
		}
	}

	if err := checkRerun(args.Job, args.Rerun); err != nil {
		return err
	}

	// Ensure that all scaling policies have an appropriate ID
	if err := propagateScalingPolicyIDs(oldJob, args.Job); err != nil {
		return err
	}

	// Whether the registration would wait for approval (Norca): a version
	// is registered only when the spec changed.
	args.Job.Gated, args.Job.WorkVersions = false, nil
	if oldJob == nil || oldJob.SpecChanged(args.Job) {
		if reply.Gated, err = gatedVersion(snap, oldJob, args.Job); err != nil {
			return err
		}
	}

	// The plan refuses what the registration refuses (re-review finding
	// N6): a version that waits for approval needs an update strategy in
	// every group.
	if reply.Gated {
		marked := args.Job.Copy()
		marked.Gated = true
		if err := marked.CheckGatedVersion(); err != nil {
			return structs.NewErrRPCCoded(http.StatusBadRequest, err.Error())
		}
	}

	if diffOnly {
		if args.Diff {
			jobDiff, err := oldJob.Diff(args.Job, true)
			if err != nil {
				return fmt.Errorf("failed to create job diff: %v", err)
			}
			reply.Diff = jobDiff
		}
		if oldJob != nil {
			reply.JobModifyIndex, reply.Index = oldJob.JobModifyIndex, oldJob.JobModifyIndex
		}
		return nil
	}

	var index uint64
	var updatedIndex uint64

	if oldJob != nil {
		index = oldJob.JobModifyIndex

		// We want to reuse deployments where possible, so only insert the job if
		// it has changed or the job didn't exist
		if args.Rerun || oldJob.SpecChanged(args.Job) {
			// Insert the updated Job into the snapshot
			updatedIndex = oldJob.JobModifyIndex + 1
			upsert := snap.UpsertJob
			if args.Rerun {
				upsert = snap.UpsertJobRerun
			}
			if err := upsert(structs.IgnoreUnknownTypeFlag, updatedIndex, nil, args.Job); err != nil {
				return err
			}
		}
	} else if oldJob == nil {
		// Insert the updated Job into the snapshot
		err := snap.UpsertJob(structs.IgnoreUnknownTypeFlag, 100, nil, args.Job)
		if err != nil {
			return err
		}
	}

	// Create an eval and mark it as requiring annotations and insert that as well
	now := time.Now().UnixNano()
	eval := &structs.Evaluation{
		ID:             uuid.Generate(),
		Namespace:      args.RequestNamespace(),
		Priority:       args.Job.Priority,
		Type:           args.Job.Type,
		TriggeredBy:    structs.EvalTriggerJobRegister,
		JobID:          args.Job.ID,
		JobModifyIndex: updatedIndex,
		Status:         structs.EvalStatusPending,
		AnnotatePlan:   true,
		// Timestamps are added for consistency but this eval is never persisted
		CreateTime: now,
		ModifyTime: now,
	}

	// Ignore eval event creation during snapshot eval creation
	snap.UpsertEvals(structs.IgnoreUnknownTypeFlag, 100, []*structs.Evaluation{eval})

	// Create an in-memory Planner that returns no errors and stores the
	// submitted plan and created evals.
	planner := &planPlanner{srv: j.srv, Harness: &scheduler.Harness{
		State: &snap.StateStore,
	}}

	// Create the scheduler and run it
	sched, err := scheduler.NewScheduler(eval.Type, j.logger, j.srv.workersEventCh, snap, planner)
	if err != nil {
		return err
	}

	if err := sched.Process(eval); err != nil {
		return err
	}

	// Annotate and store the diff
	if plans := len(planner.Plans); plans != 1 {
		return fmt.Errorf("scheduler resulted in an unexpected number of plans: %v", plans)
	}
	annotations := planner.Plans[0].Annotations
	if args.Diff {
		jobDiff, err := oldJob.Diff(args.Job, true)
		if err != nil {
			return fmt.Errorf("failed to create job diff: %v", err)
		}

		if err := scheduler.Annotate(jobDiff, planner.Plans[0], oldJob, args.Job); err != nil {
			return fmt.Errorf("failed to annotate job diff: %v", err)
		}
		reply.Diff = jobDiff
	}

	// Grab the failures
	if len(planner.Evals) != 1 {
		return fmt.Errorf("scheduler resulted in an unexpected number of eval updates: %v", planner.Evals)
	}
	updatedEval := planner.Evals[0]

	// If it is a periodic job calculate the next launch
	if args.Job.IsPeriodic() && args.Job.Periodic.Enabled {
		reply.NextPeriodicLaunch, err = args.Job.Periodic.Next(time.Now().In(args.Job.Periodic.GetLocation()))
		if err != nil {
			return fmt.Errorf("Failed to parse cron expression: %v", err)
		}
	}

	reply.FailedTGAllocs = updatedEval.FailedTGAllocs
	reply.JobModifyIndex = index
	reply.Annotations = annotations
	reply.CreatedEvals = planner.CreateEvals
	reply.Index = index
	return nil
}

// planPlanner is the planner of a job plan: it stores the plan, and answers the scheduler as
// the worker does that runs the evaluation (Norca).
type planPlanner struct {
	*scheduler.Harness
	srv *Server
}

// ServersMeetMinimumVersion decides about allocations of disconnected clients.
func (p *planPlanner) ServersMeetMinimumVersion(minVersion *version.Version, checkFailedServers bool) bool {
	return ServersMeetMinimumVersion(p.srv.Members(), p.srv.Region(), minVersion, checkFailedServers)
}

// validateJobUpdate ensures updates to a job are valid.
func validateJobUpdate(old, new *structs.Job) error {
	// Validate Dispatch not set on new Jobs
	if old == nil {
		if new.Dispatched {
			return fmt.Errorf("job can't be submitted with 'Dispatched' set")
		}
		return nil
	}

	// Type transitions are disallowed
	if old.Type != new.Type {
		return fmt.Errorf("cannot update job from type %q to %q", old.Type, new.Type)
	}

	// Transitioning to/from periodic is disallowed
	if old.IsPeriodic() && !new.IsPeriodic() {
		return fmt.Errorf("cannot update periodic job to being non-periodic")
	}
	if new.IsPeriodic() && !old.IsPeriodic() {
		return fmt.Errorf("cannot update non-periodic job to being periodic")
	}

	// Transitioning to/from parameterized is disallowed
	if old.IsParameterized() && !new.IsParameterized() {
		return fmt.Errorf("cannot update parameterized job to being non-parameterized")
	}
	if new.IsParameterized() && !old.IsParameterized() {
		return fmt.Errorf("cannot update non-parameterized job to being parameterized")
	}

	if old.Dispatched != new.Dispatched {
		return fmt.Errorf("field 'Dispatched' is read-only")
	}

	return nil
}

// Dispatch a parameterized job.
func (j *Job) Dispatch(args *structs.JobDispatchRequest, reply *structs.JobDispatchResponse) error {
	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.Dispatch", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "dispatch"}, time.Now())

	// Check for submit-job permissions
	aclObj, err := j.srv.ResolveACL(args)
	if err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityDispatchJob) {
		return structs.ErrPermissionDenied
	}

	if ok, err := registrationsAreAllowed(aclObj, j.srv.State()); !ok || err != nil {
		j.logger.Warn("job dispatch is currently disabled for non-management ACL")
		return structs.ErrJobRegistrationDisabled
	}

	// Lookup the parameterized job
	if args.JobID == "" {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "missing parameterized job ID")
	}

	snap, err := j.srv.fsm.State().Snapshot()
	if err != nil {
		return err
	}
	ws := memdb.NewWatchSet()
	parameterizedJob, err := snap.JobByID(ws, args.RequestNamespace(), args.JobID)
	if err != nil {
		return err
	}
	if parameterizedJob == nil {
		return structs.NewErrRPCCoded(http.StatusNotFound, "parameterized job not found")
	}

	if !parameterizedJob.IsParameterized() {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "Specified job %q is not a parameterized job", args.JobID)
	}

	if parameterizedJob.Stop {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "Specified job %q is stopped", args.JobID)
	}

	// Validate the arguments
	if err := checkDispatchReservedMeta(args.Meta); err != nil {
		return err
	}
	if err := validateDispatchRequest(args, parameterizedJob); err != nil {
		return refused(err)
	}

	// Avoid creating new dispatched jobs for retry requests, by using the idempotency token
	if args.IdempotencyToken != "" {
		existingJob, err := dispatchedWithToken(snap, ws, parameterizedJob.Namespace, parameterizedJob.ID, args.IdempotencyToken)
		if err != nil {
			errMsg := "failed to retrieve jobs for idempotency check"
			j.logger.Error("failed to retrieve jobs for idempotency check", "error", err)
			return fmt.Errorf("%s", errMsg)
		}
		if existingJob != nil {
			// The existing job has not yet been garbage collected.
			// Registering a new job would violate the idempotency token.
			// Return the existing job.
			reply.JobCreateIndex = existingJob.CreateIndex
			reply.DispatchedJobID = existingJob.ID
			reply.Index = existingJob.ModifyIndex

			return nil
		}
	}

	// Derive the child job and commit it via Raft - with initial status
	dispatchJob := parameterizedJob.Copy()
	dispatchJob.ID = structs.DispatchedID(parameterizedJob.ID, args.IdPrefixTemplate, time.Now())
	dispatchJob.ParentID = parameterizedJob.ID
	dispatchJob.Name = dispatchJob.ID
	dispatchJob.SetSubmitTime()
	dispatchJob.Dispatched = true
	dispatchJob.Status = ""
	dispatchJob.StatusDescription = ""
	dispatchJob.DispatchIdempotencyToken = args.IdempotencyToken

	// Merge in the meta data
	for k, v := range args.Meta {
		if dispatchJob.Meta == nil {
			dispatchJob.Meta = make(map[string]string, len(args.Meta))
		}
		dispatchJob.Meta[k] = v
	}

	// Compress the payload
	dispatchJob.Payload = snappy.Encode(nil, args.Payload)

	if err := refusedIfBlocked(checkBlockedVMImages(snap, nil, dispatchJob, false)); err != nil {
		return err
	}

	// The child is a new job with the meta and the payload of the caller:
	// the admission policies and the validating webhooks decide on it.
	if _, err := j.enforceAdmission(structs.AdmissionOperationDispatch, dispatchJob, admissionUser(args), keptCounts{}, ""); err != nil {
		return err
	}

	regReq := &structs.JobRegisterRequest{
		Job:          dispatchJob,
		WriteRequest: args.WriteRequest,
	}

	// The evaluation of the job goes into the same Raft entry as the job: a
	// job written without its evaluation (a failed second write) would never
	// be scheduled. A periodic job gets no evaluation.
	if !dispatchJob.IsPeriodic() {
		now := time.Now().UnixNano()
		regReq.Eval = &structs.Evaluation{
			ID:          uuid.Generate(),
			Namespace:   args.RequestNamespace(),
			Priority:    dispatchJob.Priority,
			Type:        dispatchJob.Type,
			TriggeredBy: structs.EvalTriggerJobRegister,
			JobID:       dispatchJob.ID,
			Status:      structs.EvalStatusPending,
			CreateTime:  now,
			ModifyTime:  now,
		}
	}

	// Commit this update via Raft
	_, jobCreateIndex, err := j.srv.raftApply(structs.JobRegisterRequestType, regReq)
	var taken *dispatchTokenTakenError
	if errors.As(err, &taken) {
		// another dispatch with the same token made its job first
		reply.JobCreateIndex = taken.job.CreateIndex
		reply.DispatchedJobID = taken.job.ID
		reply.Index = taken.job.ModifyIndex
		return nil
	}
	if err != nil {
		j.logger.Error("dispatched job register failed", "error", err)
		return err
	}

	reply.JobCreateIndex = jobCreateIndex
	reply.DispatchedJobID = dispatchJob.ID
	reply.Index = jobCreateIndex
	if regReq.Eval != nil {
		reply.EvalID = regReq.Eval.ID
		reply.EvalCreateIndex = jobCreateIndex
	}

	return nil
}

// validateDispatchIDPrefixTemplate checks the IdPrefixTemplate of a dispatch
// (review finding SEC-31). It becomes part of the ID of the dispatched job,
// which is registered without Job.Validate, so the rules of a job ID apply
// here: no space and no null character, and no other whitespace or control
// character either; valid UTF-8, at most DispatchIDPrefixTemplateLimit bytes.
func validateDispatchIDPrefixTemplate(prefix string) error {
	if l := len(prefix); l > DispatchIDPrefixTemplateLimit {
		return structs.NewErrRPCCodedf(http.StatusBadRequest,
			"ID prefix template exceeds maximum length; %d > %d", l, DispatchIDPrefixTemplateLimit)
	}
	if !utf8.ValidString(prefix) {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "ID prefix template is not valid UTF-8")
	}
	for _, r := range prefix {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return structs.NewErrRPCCodedf(http.StatusBadRequest,
				"ID prefix template contains a space or a control character: %q", prefix)
		}
	}
	return nil
}

// validateDispatchRequest returns whether the request is valid given the
// parameterized job.
func validateDispatchRequest(req *structs.JobDispatchRequest, job *structs.Job) error {
	// Check the payload constraint is met
	hasInputData := len(req.Payload) != 0
	if job.ParameterizedJob.Payload == structs.DispatchPayloadRequired && !hasInputData {
		return fmt.Errorf("Payload is not provided but required by parameterized job")
	} else if job.ParameterizedJob.Payload == structs.DispatchPayloadForbidden && hasInputData {
		return fmt.Errorf("Payload provided but forbidden by parameterized job")
	}

	// Check the payload doesn't exceed the size limit
	if l := len(req.Payload); l > DispatchPayloadSizeLimit {
		return fmt.Errorf("Payload exceeds maximum size; %d > %d", l, DispatchPayloadSizeLimit)
	}

	if err := validateDispatchIDPrefixTemplate(req.IdPrefixTemplate); err != nil {
		return err
	}

	// The meta is stored with the dispatched job as the payload is, so it is
	// limited as well (review finding SEC-31).
	metaSize := 0
	for k, v := range req.Meta {
		metaSize += len(k) + len(v)
	}
	if metaSize > DispatchMetaSizeLimit {
		return structs.NewErrRPCCodedf(http.StatusBadRequest,
			"Meta exceeds maximum size; %d > %d", metaSize, DispatchMetaSizeLimit)
	}

	// Check if the metadata is a set
	keys := make(map[string]struct{}, len(req.Meta))
	for k := range req.Meta {
		if _, ok := keys[k]; ok {
			return fmt.Errorf("Duplicate key %q in passed metadata", k)
		}
		keys[k] = struct{}{}
	}

	required := set.From(job.ParameterizedJob.MetaRequired)
	optional := set.From(job.ParameterizedJob.MetaOptional)

	// Check the metadata key constraints are met
	unpermitted := make(map[string]struct{})
	for k := range req.Meta {
		req := required.Contains(k)
		opt := optional.Contains(k)
		if !req && !opt {
			unpermitted[k] = struct{}{}
		}
	}

	if len(unpermitted) != 0 {
		flat := make([]string, 0, len(unpermitted))
		for k := range unpermitted {
			flat = append(flat, k)
		}

		return fmt.Errorf("Dispatch request included unpermitted metadata keys: %v", flat)
	}

	missing := make(map[string]struct{})
	for _, k := range job.ParameterizedJob.MetaRequired {
		if _, ok := req.Meta[k]; !ok {
			missing[k] = struct{}{}
		}
	}

	if len(missing) != 0 {
		flat := make([]string, 0, len(missing))
		for k := range missing {
			flat = append(flat, k)
		}

		return fmt.Errorf("Dispatch did not provide required meta keys: %v", flat)
	}

	return nil
}

// ScaleStatus retrieves the scaling status for a job
func (j *Job) ScaleStatus(args *structs.JobScaleStatusRequest,
	reply *structs.JobScaleStatusResponse) error {

	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward("Job.ScaleStatus", args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "scale_status"}, time.Now())

	// Check for autoscaler permissions
	if aclObj, err := j.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil {
		hasReadJob := aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityReadJob)
		hasReadJobScaling := aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityReadJobScaling)
		if !(hasReadJob || hasReadJobScaling) {
			return structs.ErrPermissionDenied
		}
	}

	// Setup the blocking query
	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, state *state.StateStore) error {

			// We need the job and the job summary
			job, err := state.JobByID(ws, args.RequestNamespace(), args.JobID)
			if err != nil {
				return err
			}
			if job == nil {
				// HTTPServer.jobScaleStatus() will 404 if this is nil
				reply.JobScaleStatus = nil

				// reply with latest index, since if the job does get created,
				// it must necessarily be later than current latest.
				reply.Index, err = state.LatestIndex()
				return err
			}

			events, eventsIndex, err := state.ScalingEventsByJob(ws, args.RequestNamespace(), args.JobID)
			if err != nil {
				return err
			}
			if events == nil {
				events = make(map[string][]*structs.ScalingEvent)
			}

			var allocs []*structs.Allocation
			var allocsIndex uint64
			allocs, err = state.AllocsByJob(ws, job.Namespace, job.ID, false)
			if err != nil {
				return err
			}

			// Setup the output
			reply.JobScaleStatus = &structs.JobScaleStatus{
				JobID:          job.ID,
				Namespace:      job.Namespace,
				JobCreateIndex: job.CreateIndex,
				JobModifyIndex: job.ModifyIndex,
				JobStopped:     job.Stop,
				TaskGroups:     make(map[string]*structs.TaskGroupScaleStatus),
			}

			for _, tg := range job.TaskGroups {
				tgScale := &structs.TaskGroupScaleStatus{
					Desired: tg.Count,
				}
				tgScale.Events = events[tg.Name]
				reply.JobScaleStatus.TaskGroups[tg.Name] = tgScale
			}

			for _, alloc := range allocs {
				// TODO: ignore canaries until we figure out what we should do with canaries
				if alloc.DeploymentStatus != nil && alloc.DeploymentStatus.Canary {
					continue
				}
				if alloc.TerminalStatus() {
					continue
				}
				tgScale, ok := reply.JobScaleStatus.TaskGroups[alloc.TaskGroup]
				if !ok || tgScale == nil {
					continue
				}
				tgScale.Placed++
				if alloc.ClientStatus == structs.AllocClientStatusRunning {
					tgScale.Running++
				}
				if alloc.DeploymentStatus != nil && alloc.DeploymentStatus.HasHealth() {
					if alloc.DeploymentStatus.IsHealthy() {
						tgScale.Healthy++
					} else if alloc.DeploymentStatus.IsUnhealthy() {
						tgScale.Unhealthy++
					}
				}
				if alloc.ModifyIndex > allocsIndex {
					allocsIndex = alloc.ModifyIndex
				}
			}

			maxIndex := job.ModifyIndex
			if eventsIndex > maxIndex {
				maxIndex = eventsIndex
			}
			if allocsIndex > maxIndex {
				maxIndex = allocsIndex
			}
			reply.Index = maxIndex

			// Set the query response
			j.srv.setQueryMeta(&reply.QueryMeta)
			return nil
		}}
	return j.srv.blockingRPC(&opts)
}

// GetServiceRegistrations returns a list of service registrations which belong
// to the passed job ID.
func (j *Job) GetServiceRegistrations(
	args *structs.JobServiceRegistrationsRequest,
	reply *structs.JobServiceRegistrationsResponse) error {

	authErr := j.srv.Authenticate(j.ctx, args)
	if done, err := j.srv.forward(structs.JobServiceRegistrationsRPCMethod, args, args, reply); done {
		return err
	}
	j.srv.MeasureRPCRate("job", structs.RateMetricList, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "job", "get_service_registrations"}, time.Now())

	// If ACLs are enabled, ensure the caller has the read-job namespace
	// capability.
	aclObj, err := j.srv.ResolveACL(args)
	if err != nil {
		return err
	} else if aclObj != nil {
		if !aclObj.AllowNsOp(args.RequestNamespace(), acl.NamespaceCapabilityReadJob) {
			return structs.ErrPermissionDenied
		}
	}

	// Set up the blocking query.
	return j.srv.blockingRPC(&blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, stateStore *state.StateStore) error {

			job, err := stateStore.JobByID(ws, args.RequestNamespace(), args.JobID)
			if err != nil {
				return err
			}

			// Guard against the job not-existing. Do not create an empty list
			// to allow the API to determine whether the job was found or not.
			if job == nil {
				return nil
			}

			// Perform the state query to get an iterator.
			iter, err := stateStore.GetServiceRegistrationsByJobID(ws, args.RequestNamespace(), args.JobID)
			if err != nil {
				return err
			}

			// Set up our output after we have checked the error.
			services := make([]*structs.ServiceRegistration, 0)

			// Iterate the iterator, appending all service registrations
			// returned to the reply.
			for raw := iter.Next(); raw != nil; raw = iter.Next() {
				services = append(services, raw.(*structs.ServiceRegistration))
			}
			reply.Services = services

			// Use the index table to populate the query meta as we have no way
			// of tracking the max index on deletes.
			return j.srv.setReplyQueryMeta(stateStore, state.TableServiceRegistrations, &reply.QueryMeta)
		},
	})
}
