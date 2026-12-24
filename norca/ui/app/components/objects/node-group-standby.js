/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Component from '@glimmer/component';
import { tracked } from '@glimmer/tracking';
import { inject as service } from '@ember/service';
import { modifier } from 'ember-modifier';
import { waitForPromise } from '@ember/test-waiters';
import { errorMessage } from 'nomad-ui/utils/norca-api';
import { loadStandby } from 'nomad-ui/utils/node-scaling';

/**
 * The standby of a node group: what its headroom asks for, how many nodes
 * stand ready without work, and the static nodes that count for the group.
 * The last two come from the node list and the allocations, with the rights
 * of the token: without the right to read nodes there is no number and no
 * name.
 *
 *   <Objects::NodeGroupStandby @object={{this.object}} />
 */
export default class ObjectsNodeGroupStandby extends Component {
  @service token;

  @tracked standby = null;
  @tracked error = null;

  get spec() {
    return this.args.object?.Spec || {};
  }

  // The wish of the group, and whether a window of the schedule changes it.
  wanted(field, unit) {
    const inWindow = Object.values(this.spec.schedule || {}).some(
      (w) => w[field] !== undefined
    );
    const value = `${this.spec[field] || 0}${unit}`;
    return inWindow ? `${value}, or what an active window says` : value;
  }

  // Whether the token sees the work of all namespaces.
  get seesAllWork() {
    return (
      !this.token.aclEnabled || this.token.selfToken?.type === 'management'
    );
  }

  get ready() {
    if (this.error) return this.error;
    if (!this.standby) return 'loading';
    const { ready } = this.standby;
    if (ready === null) return 'no nodes are wanted';
    return this.seesAllWork || ready === 0 ? ready : `at most ${ready}`;
  }

  get showsBound() {
    return String(this.ready).startsWith('at most');
  }

  get items() {
    return [
      { title: 'Nodes wanted', value: this.wanted('headroom_nodes', '') },
      {
        title: 'Free capacity wanted',
        value: this.wanted('headroom_percent', ' %'),
      },
      { title: 'Standing ready', value: this.ready },
      {
        title: 'Static nodes that count',
        value: this.error || (this.standby?.statics.length ?? 'loading'),
      },
    ];
  }

  get statics() {
    return this.standby?.statics || [];
  }

  async load(object) {
    let standby = null;
    let error = null;
    try {
      standby = await loadStandby(this.token, object);
    } catch (e) {
      error =
        e.status === 403
          ? 'needs the right to read nodes'
          : `not known: ${errorMessage(e)}`;
    }
    // The object can have changed while it was read.
    if (this.isDestroying || this.isDestroyed || object !== this.args.object)
      return;
    this.standby = standby;
    this.error = error;
  }

  setup = modifier((element, [object]) => {
    if (object) waitForPromise(Promise.resolve().then(() => this.load(object)));
  });
}
