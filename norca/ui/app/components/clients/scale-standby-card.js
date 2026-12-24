/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Component from '@glimmer/component';
import { inject as service } from '@ember/service';
import { standbyGroups, standbyProblem } from 'nomad-ui/utils/node-scaling';

/**
 * The node groups that a node stands by for (norca.scale_standby in its
 * meta), each with a link and whether the node counts for it now. Nothing for
 * a node that names none. A token that can't read node groups gets the names
 * only.
 *
 *   <Clients::ScaleStandbyCard @node={{this.model}} />
 */
export default class ClientsScaleStandbyCard extends Component {
  @service nodeScaling;

  constructor() {
    super(...arguments);
    this.nodeScaling.refresh();
  }

  get rows() {
    const n = this.args.node;
    const meta = n?.meta?.raw || {};
    const node = {
      pool: n?.nodePool,
      datacenter: n?.datacenter,
      ready: n?.status === 'ready' && n?.isEligible && !n?.isDraining,
      meta,
    };
    return standbyGroups(meta).map((name) => {
      if (!this.nodeScaling.loaded || !this.nodeScaling.canRead)
        return { name, tone: 'neutral', label: 'not known' };
      const group = this.nodeScaling.group(name);
      if (!group)
        return {
          name,
          tone: 'warning',
          label: 'does not count: there is no such group',
        };
      const problem = standbyProblem(node, group.Spec || {});
      return {
        name,
        exists: true,
        tone: problem ? 'warning' : 'success',
        label: problem ? `does not count: ${problem}` : 'stands by',
      };
    });
  }
}
