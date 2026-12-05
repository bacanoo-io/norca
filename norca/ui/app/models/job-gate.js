/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { attr } from '@ember-data/model';
import Fragment from 'ember-data-model-fragments/fragment';
import { fragmentOwner } from 'ember-data-model-fragments/attributes';

// The gate block of a job (Job.Gate): with approval, every deployment of a
// submitted version waits for an operator's approval.
export default class JobGate extends Fragment {
  @fragmentOwner() job;

  @attr('boolean') approval;
}
