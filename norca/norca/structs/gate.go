// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
)

// The approval gate (Norca): a job with gate { approval = true } holds every
// deployment of a submitted version in pending until an operator approves it
// (Deployment.Run) or rejects it (Deployment.Fail).

const (
	// DeploymentStatusDescriptionWaitingForApproval is the description of a
	// gated deployment that waits for approval.
	DeploymentStatusDescriptionWaitingForApproval = "Deployment is waiting for approval"

	// DeploymentStatusDescriptionRejected is the description of a gated
	// deployment that an operator rejected.
	DeploymentStatusDescriptionRejected = "Deployment rejected"

	// DeploymentGateApproved and DeploymentGateRejected are the decisions of
	// a gate; an empty decision is a gate that waits.
	DeploymentGateApproved = "approved"
	DeploymentGateRejected = "rejected"
)

// JobGate is the gate block of a job.
type JobGate struct {
	// Approval holds every deployment of a submitted version of the job in
	// pending until an operator approves or rejects it.
	Approval bool
}

// Copy returns a copy of the gate.
func (g *JobGate) Copy() *JobGate {
	if g == nil {
		return nil
	}
	c := *g
	return &c
}

// HasApprovalGate reports whether the job spec asks for the approval gate.
func (j *Job) HasApprovalGate() bool {
	return j != nil && j.Gate != nil && j.Gate.Approval
}

// validateGate checks that a job with the approval gate creates
// deployments: only the task groups of a service job with an update
// strategy do, so a gate on any other job would hold nothing, and a group
// without one would change without waiting. A gate without approval is no
// gate (review finding M10).
func (j *Job) validateGate() error {
	if !j.HasApprovalGate() {
		return nil
	}
	if j.Type != JobTypeService {
		return fmt.Errorf("gate: a %s job creates no deployments to hold; the gate is for service jobs", j.Type)
	}
	if tg := j.groupWithoutUpdate(); tg != "" {
		return fmt.Errorf("gate: task group %q has no update strategy with max_parallel above 0, so its changes would not wait for approval", tg)
	}
	return nil
}

// groupWithoutUpdate returns the name of a task group without an update
// strategy, empty when every group has one.
func (j *Job) groupWithoutUpdate() string {
	for _, tg := range j.TaskGroups {
		if tg != nil && tg.Update.IsEmpty() {
			return tg.Name
		}
	}
	return ""
}

// CheckGatedVersion checks that a version marked gated (Job.Gated) can wait
// for approval: every task group needs an update strategy, so that the
// version creates a deployment to hold. It matters for a version without
// the gate block whose previous version has it (review finding I3).
func (j *Job) CheckGatedVersion() error {
	if !j.Gated {
		return nil
	}
	if tg := j.groupWithoutUpdate(); tg != "" {
		return fmt.Errorf("this version of job %q waits for approval, as the job or its current version has gate { approval = true }; "+
			"every task group needs an update strategy with max_parallel above 0 so that its deployment waits, and task group %q has none", j.ID, tg)
	}
	return nil
}

// DeploymentGate is the approval gate of a deployment, set when the
// deployment was created for a gated version of its job.
type DeploymentGate struct {
	// WaitingSince is when the gated deployment was created (UnixNano).
	WaitingSince int64

	// Decision is empty while the gate waits, then DeploymentGateApproved
	// or DeploymentGateRejected.
	Decision string

	// DecidedBy is who decided: the accessor ID of the ACL token, or
	// "alloc:<allocation ID>" for a workload identity; empty with ACLs
	// disabled.
	DecidedBy string

	// DecidedAt is when the gate was decided (UnixNano).
	DecidedAt int64
}

// Copy returns a copy of the gate.
func (g *DeploymentGate) Copy() *DeploymentGate {
	if g == nil {
		return nil
	}
	c := *g
	return &c
}

// WaitsForApproval reports whether the deployment is a gated one that waits
// for approval: pending, with a gate.
func (d *Deployment) WaitsForApproval() bool {
	return d != nil && d.Status == DeploymentStatusPending && d.Gate != nil
}
