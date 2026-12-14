/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { apiRequest } from 'nomad-ui/utils/norca-api';
import { deploymentProgress } from 'nomad-ui/utils/dashboard-data';

// Deployments across jobs. A deployment of a job with
// an approval gate starts pending and waits until an operator approves
// (runs) or rejects (fails) it.

export const ACTIVE = ['running', 'paused', 'pending', 'initializing'];

export function listDeployments(token, namespace) {
  return apiRequest(token, '/v1/deployments', {
    params: { namespace },
  });
}

export function getDeployment(token, id) {
  return apiRequest(token, `/v1/deployment/${encodeURIComponent(id)}`);
}

export function deploymentAllocations(token, id) {
  return apiRequest(
    token,
    `/v1/deployment/allocations/${encodeURIComponent(id)}`
  );
}

// Approve (`run`) or reject (`fail`) a deployment that waits for approval.
export function deploymentAction(token, action, id) {
  return apiRequest(
    token,
    `/v1/deployment/${action}/${encodeURIComponent(id)}`,
    {
      method: 'PUT',
      data: { DeploymentID: id },
    }
  );
}

export function progressSegments(deployment) {
  const p = deploymentProgress(deployment);
  return {
    ...p,
    segments: [
      { label: 'healthy', value: p.healthy, color: 'green' },
      { label: 'unhealthy', value: p.unhealthy, color: 'red' },
      {
        label: 'remaining',
        value: Math.max(0, p.desired - p.healthy - p.unhealthy),
        color: 'secondary',
      },
    ],
  };
}

export function nanosToDate(nanos) {
  return nanos ? new Date(Math.floor(nanos / 1000000)) : null;
}

// The approval gate of a deployment of the API (Gate: WaitingSince,
// Decision, DecidedBy, DecidedAt; the times in UnixNano) with the times as
// dates, or null when the deployment has no gate. The shape is the one of
// the deployment-gate fragment of the Ember Data model.
export function deploymentGate(deployment) {
  const gate = deployment?.Gate;
  if (!gate) return null;
  return {
    waitingSince: nanosToDate(gate.WaitingSince),
    decision: gate.Decision || '',
    decidedBy: gate.DecidedBy || '',
    decidedAt: nanosToDate(gate.DecidedAt),
  };
}

// A gated deployment waits for approval while it is pending and nobody has
// decided yet. `gate` has the shape of deploymentGate.
export function waitsForApproval(status, gate) {
  return status === 'pending' && !!gate && !gate.decision;
}
