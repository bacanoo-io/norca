/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { apiRequest } from 'nomad-ui/utils/norca-api';
import { deploymentProgress } from 'nomad-ui/utils/dashboard-data';

// Deployments across jobs and regions. A job runs in one region; every
// region keeps the deployments of its own jobs.

export const ACTIVE = ['running', 'paused', 'pending', 'initializing'];

export function listDeployments(token, region, namespace) {
  return apiRequest(token, '/v1/deployments', {
    params: { region, namespace },
  });
}

export function getDeployment(token, region, id) {
  return apiRequest(token, `/v1/deployment/${encodeURIComponent(id)}`, {
    params: { region },
  });
}

export function deploymentAllocations(token, region, id) {
  return apiRequest(
    token,
    `/v1/deployment/allocations/${encodeURIComponent(id)}`,
    { params: { region } }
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

export function needsPromotion(deployment) {
  return Object.values(deployment?.TaskGroups || {}).some(
    (g) => g.DesiredCanaries > 0 && !g.Promoted
  );
}
