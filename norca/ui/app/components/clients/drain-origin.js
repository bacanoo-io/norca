/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Component from '@glimmer/component';

/**
 * Who started a drain and why: @lastDrain is the drain metadata of the node,
 * @nodeId the node's own ID (it tells the node's shutdown drain, accessor
 * `node:<node ID>`, from the mark of another node).
 */
export default class ClientsDrainOrigin extends Component {
  get accessor() {
    return this.args.lastDrain?.accessorID || '';
  }

  /**
   * The optional parts that follow the reason of a rebalancer drain, joined
   * with `, ` so that none sits in front of a missing neighbour.
   */
  get details() {
    const { fragmentation, scope, requestedBy } = this.args.lastDrain || {};
    return [
      fragmentation && `fragmentation ${fragmentation}`,
      scope && `scope ${scope}`,
      requestedBy && `requested by ${requestedBy}`,
    ]
      .filter(Boolean)
      .join(', ');
  }

  get isOwnShutdown() {
    return (
      Boolean(this.args.nodeId) && this.accessor === `node:${this.args.nodeId}`
    );
  }
}
