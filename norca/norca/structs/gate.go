// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"errors"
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

// validateGate checks that a job with a gate creates deployments: only the
// task groups of a service job with an update strategy do, so a gate on any
// other job would hold nothing.
func (j *Job) validateGate() error {
	if j.Gate == nil {
		return nil
	}
	if j.Type != JobTypeService {
		return fmt.Errorf("gate: a %s job creates no deployments to hold; the gate is for service jobs", j.Type)
	}
	for _, tg := range j.TaskGroups {
		if tg != nil && !tg.Update.IsEmpty() {
			return nil
		}
	}
	return errors.New("gate: no task group has an update strategy with max_parallel above 0, so the job creates no deployments to hold")
}

// DeploymentGate is the approval gate of a deployment, set when the
// deployment was created for a gated version of its job.
type DeploymentGate struct {
	// WaitingSince is when the gated deployment was created (UnixNano).
	WaitingSince int64

	// Decision is empty while the gate waits, then DeploymentGateApproved
	// or DeploymentGateRejected.
	Decision string

	// DecidedBy is the accessor ID of the ACL token that decided; empty
	// with ACLs disabled.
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
