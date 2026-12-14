/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Component from '@glimmer/component';
import { tracked } from '@glimmer/tracking';
import { inject as service } from '@ember/service';
import { modifier } from 'ember-modifier';
import { waitForPromise } from '@ember/test-waiters';
import config from 'nomad-ui/config/environment';
import { apiRequest, errorMessage } from 'nomad-ui/utils/norca-api';
import {
  listServices,
  serviceInstances,
  healthSummary,
  mtlsMode,
} from 'nomad-ui/utils/networking';
import LocalList from 'nomad-ui/utils/local-list';

const POLL_MS = 30000;

/**
 * The native service catalog: every service of the namespaces in scope
 * with the health of its instances (passing, warning, critical, and how
 * many take part in discovery), tags and mTLS mode.
 * Live from the Service topic.
 */
export default class ServicesList extends Component {
  @service token;
  @service frame;
  @service eventStream;

  @tracked result = {};
  @tracked roots = null;
  @tracked isLoading = true;

  get namespace() {
    return this.frame.namespace || '*';
  }

  get scopeLabel() {
    return this.namespace === '*'
      ? 'All namespaces'
      : `Namespace ${this.namespace}`;
  }

  columns = [
    { key: 'name', label: 'Service', sortable: true, hideable: false },
    { key: 'namespace', label: 'Namespace', sortable: true },
    { key: 'healthy', label: 'Healthy', sortable: true },
    { key: 'tags', label: 'Tags' },
    { key: 'mtls', label: 'mTLS', sortable: true },
  ];

  list = new LocalList({
    sortBy: 'name',
    searchProps: ['name', 'namespace', 'tagText'],
  });

  get tableRows() {
    return this.list.rows(this.rows);
  }

  get rows() {
    return (this.result.services || [])
      .map((s) => ({
        key: `${s.namespace}/${s.name}`,
        name: s.name,
        namespace: s.namespace,
        health: s.health,
        healthy: s.health ? s.health.passing : null,
        external: s.external,
        tags: s.tags,
        tagText: s.tags.join(' '),
        mtls: s.mtls || '',
      }))
      .sort((a, b) =>
        a.name === b.name
          ? a.namespace.localeCompare(b.namespace)
          : a.name.localeCompare(b.name)
      );
  }

  get totals() {
    const t = { services: 0, instances: 0, passing: 0, excluded: 0 };
    for (const s of this.result.services || []) {
      t.services++;
      t.instances += s.health.total;
      t.passing += s.health.passing;
      t.excluded += s.health.total - s.health.discoverable;
    }
    return t;
  }

  get activeRoot() {
    const roots = this.roots?.Roots || [];
    return roots.find((r) => r.ID === this.roots.ActiveRootID) || null;
  }

  get error() {
    return this.result.error;
  }

  async fetch() {
    const result = { services: [] };
    try {
      const { body, index } = await listServices(this.token, this.namespace);
      result.index = index;
      const names = (body || []).flatMap((ns) =>
        (ns.Services || []).map((s) => ({
          namespace: ns.Namespace,
          name: s.ServiceName,
          tags: s.Tags || [],
        }))
      );
      result.services = await Promise.all(
        names.map(async (s) => {
          let instances = [];
          try {
            instances =
              (await serviceInstances(this.token, s.name, s.namespace)).body ||
              [];
          } catch (e) {
            instances = [];
          }
          return {
            ...s,
            health: healthSummary(instances),
            mtls: mtlsMode(instances),
            external: instances.some((i) => i.External),
          };
        })
      );
    } catch (e) {
      result.error =
        e.status === 403
          ? 'Your token cannot read services here (read-job is needed).'
          : errorMessage(e);
    }
    return result;
  }

  async load() {
    const [result, roots] = await Promise.all([
      this.fetch(),
      apiRequest(this.token, '/v1/mtls/roots')
        .then((r) => r.body)
        .catch(() => null),
    ]);
    if (this.isDestroying || this.isDestroyed) return result;
    this.result = result;
    this.roots = roots;
    this.isLoading = false;
    return result;
  }

  setup = modifier((element, [namespace]) => {
    waitForPromise(Promise.resolve().then(() => this.load()));
    let timer = null;
    const unsubscribe = this.eventStream.subscribe({
      topics: ['Service'],
      namespace,
      onEvents: () => {
        if (timer) return;
        timer = setTimeout(() => {
          timer = null;
          waitForPromise(this.load());
        }, 2000);
      },
      onResync: async () => (await this.load())?.index || 0,
    });
    let poll = null;
    if (config.environment !== 'test') {
      poll = setInterval(() => {
        if (this.eventStream.stateFor(namespace) !== 'open')
          waitForPromise(this.load());
      }, POLL_MS);
    }
    return () => {
      unsubscribe();
      clearTimeout(timer);
      clearInterval(poll);
    };
  });
}
