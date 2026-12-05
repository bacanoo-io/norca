// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"errors"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// A group whose deployment waits for approval is held with the gate's
// reason, even with a policy that scales up during deployments, and the
// autoscaler asks for nothing.
func TestAutoscaler_HoldsAtGate(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(map[string]interface{}{
		"scale_during_deployment": structs.ScaleDuringDeploymentUpOnly,
	}), nil)
	d := structs.NewDeployment(h.job, 50)
	d.Status = structs.DeploymentStatusPending
	d.StatusDescription = structs.DeploymentStatusDescriptionWaitingForApproval
	d.Gate = &structs.DeploymentGate{WaitingSince: time.Now().UnixNano()}
	d.TaskGroups = map[string]*structs.DeploymentState{"web": {DesiredTotal: 2}}
	h.index++
	must.NoError(t, h.store.UpsertDeployment(h.index, d))

	must.NoError(t, h.evaluate())
	must.Len(t, 0, h.scaler.requests())
	status := h.runner.status.get(h.policyID())
	must.Eq(t, HoldGate, status.HoldReason)
}

// The refusal of Job.Scale while the deployment waits for approval (the
// gate was closed after the target was read) is a no-op held at the gate.
func TestAutoscaler_GateRefusalIsHeld(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	h.scaler.err = errors.New("rpc error: " + errActiveDeployment + ": " + errGateWaits)

	must.NoError(t, h.evaluate())
	must.Len(t, 1, h.scaler.requests())
	must.Eq(t, HoldGate, h.runner.status.get(h.policyID()).HoldReason)
}

// Re-review finding N1: a marked version without a pending deployment
// holds nothing (a scaling of it is what may create the deployment to
// approve); Job.Scale refuses only in the short window before its first
// evaluation, which the executor reads as the gate.
func TestAutoscaler_MarkedVersionNotHeld(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, targetValuePolicy(nil), nil)
	job, err := h.store.JobByID(nil, h.job.Namespace, h.job.ID)
	must.NoError(t, err)
	job = job.Copy()
	job.Gated = true
	h.index++
	must.NoError(t, h.store.UpsertJob(structs.MsgTypeTestSetup, h.index, nil, job))

	must.NoError(t, h.evaluate())
	must.Len(t, 1, h.scaler.requests())
}
