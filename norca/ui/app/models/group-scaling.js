/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Fragment from 'ember-data-model-fragments/fragment';
import { attr } from '@ember-data/model';
import { fragmentOwner } from 'ember-data-model-fragments/attributes';
import classic from 'ember-classic-decorator';

@classic
export default class TaskGroup extends Fragment {
  @fragmentOwner() taskGroup;

  @attr('boolean') enabled;
  @attr('number') max;
  @attr('number') min;

  @attr() policy;

  // The ID of the scaling policy the servers registered for the group.
  @attr('string') policyId;
}
