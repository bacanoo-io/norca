/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { attr } from '@ember-data/model';
import Fragment from 'ember-data-model-fragments/fragment';

export default class PlacementFailure extends Fragment {
  @attr('string') name;

  @attr('number') coalescedFailures;

  @attr('number') nodesEvaluated;
  @attr('number') nodesExhausted;
  // The exhausted nodes whose room is held by allocations that may not be preempted
  @attr('number') nodesHeld;

  // Maps keyed by relevant dimension (dc, class, constraint, etc)ith count values
  @attr() nodesAvailable;
  @attr() classFiltered;
  @attr() constraintFiltered;
  @attr() classExhausted;
  @attr() dimensionExhausted;
  @attr() quotaExhausted;
  @attr() scores;
}
