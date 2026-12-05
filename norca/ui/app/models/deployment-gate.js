/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { attr } from '@ember-data/model';
import Fragment from 'ember-data-model-fragments/fragment';
import { fragmentOwner } from 'ember-data-model-fragments/attributes';

// The approval gate of a deployment (Deployment.Gate): since when it waits,
// and the decision ("", "approved" or "rejected"), who made it (the token
// accessor ID, `alloc:<allocation ID>` for a workload identity, or empty
// when nothing was recorded) and when.
export default class DeploymentGate extends Fragment {
  @fragmentOwner() deployment;

  @attr('date') waitingSince;
  @attr('string') decision;
  @attr('string') decidedBy;
  @attr('date') decidedAt;
}
