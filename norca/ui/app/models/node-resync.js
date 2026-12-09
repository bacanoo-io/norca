/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { attr } from '@ember-data/model';
import Fragment from 'ember-data-model-fragments/fragment';
import classic from 'ember-classic-decorator';

// The open resync mark of a node: the client must resync with the cluster's
// state (a restore-bootstrap or another change of the cluster history).
@classic
export default class NodeResync extends Fragment {
  @attr('string') reason;
  @attr('string') lineage;
  @attr('number') requestedAt;
  @attr('boolean') manual;
}
