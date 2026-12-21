/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { attr } from '@ember-data/model';
import Fragment from 'ember-data-model-fragments/fragment';
import classic from 'ember-classic-decorator';

// The last drain of a node: when it ran, who started it (the accessor ID: an
// ACL accessor, `rebalancer`, `alloc:<ID>`, `autoscaler`, `node:<node ID>` for
// the node's own shutdown drain, or empty) and the meta of the drain request.
// The rebalancer marks its drains with the `norca.rebalance*` meta keys.
@classic
export default class DrainMetadata extends Fragment {
  @attr('date') startedAt;
  @attr('date') updatedAt;
  @attr('string') status;
  @attr('string') accessorID;
  @attr() meta;

  get isRebalance() {
    return (
      this.accessorID === 'rebalancer' &&
      this.meta?.['norca.rebalance'] === 'true'
    );
  }

  get reason() {
    return this.meta?.['norca.rebalance.reason'] ?? null;
  }

  get fragmentation() {
    return this.meta?.['norca.rebalance.fragmentation'] ?? null;
  }

  get scope() {
    return this.meta?.['norca.rebalance.scope'] ?? null;
  }

  get cancelReason() {
    return this.meta?.['norca.rebalance.cancel_reason'] ?? null;
  }

  get requestedBy() {
    return this.meta?.['norca.rebalance.requested_by'] ?? null;
  }
}
