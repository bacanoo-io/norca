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
import formatHost from 'nomad-ui/utils/format-host';
import {
  serviceInstances,
  listIntentions,
  healthSummary,
  inDiscovery,
} from 'nomad-ui/utils/networking';

const ROLES = ['startup', 'readiness', 'liveness'];

/**
 * A service: its instances with address, allocation,
 * the startup, readiness and liveness checks, whether discovery returns
 * them, and the intentions that name the service.
 */
export default class ServicesDetail extends Component {
  @service token;
  @service eventStream;

  @tracked rawInstances = [];
  @tracked error = null;
  @tracked intentions = [];
  @tracked isLoading = true;

  get namespace() {
    return this.args.namespace || 'default';
  }

  columns = [
    { key: 'instance', label: 'Instance' },
    { key: 'address', label: 'Address' },
    ...ROLES.map((r) => ({ key: r, label: r[0].toUpperCase() + r.slice(1) })),
    { key: 'health', label: 'Health' },
    { key: 'discovery', label: 'In discovery' },
  ];

  get instances() {
    return this.rawInstances.map((i) => {
      const checks = i.Checks || [];
      return {
        ...i,
        shortAlloc: i.AllocID ? i.AllocID.split('-')[0] : '',
        hostPort: formatHost(i.Address, i.Port) || i.Address || '–',
        roleChecks: ROLES.map((role) => {
          const c = checks.filter((x) => x.Role === role);
          if (!c.length) return null;
          const bad = c.find((x) => x.Status !== 'passing');
          return {
            status: bad ? bad.Status : 'passing',
            output: (bad || c[0]).Output,
          };
        }),
        discoverable: inDiscovery(i),
      };
    });
  }

  get summary() {
    return healthSummary(this.rawInstances);
  }

  get otherChecks() {
    return this.instances.flatMap((i) =>
      (i.Checks || [])
        .filter((c) => !c.Role)
        .map((c) => ({ ...c, instance: i.ID }))
    );
  }

  get relatedIntentions() {
    const name = this.args.name;
    return this.intentions
      .filter((i) => i.Destination === name || i.Source === name)
      .map((i) => ({
        ...i,
        direction: i.Destination === name ? 'incoming' : 'outgoing',
      }));
  }

  async load() {
    let instances = [];
    let error = null;
    try {
      instances =
        (await serviceInstances(this.token, this.args.name, this.namespace))
          .body || [];
    } catch (e) {
      error = errorMessage(e);
    }
    let intentions = [];
    try {
      intentions =
        (await listIntentions(this.token, this.namespace)).body || [];
    } catch (e) {
      intentions = [];
    }
    if (this.isDestroying || this.isDestroyed) return;
    this.rawInstances = instances;
    this.error = error;
    this.intentions = intentions;
    this.isLoading = false;
  }

  setup = modifier((element, [name, namespace]) => {
    waitForPromise(Promise.resolve().then(() => this.load()));
    return this.eventStream.subscribe({
      topics: ['Service', 'ServiceIntention'],
      namespace,
      onEvents: (events) => {
        if (
          events.some(
            (e) =>
              e.Topic === 'ServiceIntention' ||
              e.Payload?.Service?.ServiceName === name
          )
        )
          waitForPromise(this.load());
      },
      onResync: () => this.load(),
    });
  });
}
