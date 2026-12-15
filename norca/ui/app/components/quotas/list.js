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
  listQuotas,
  listUsages,
  limitFor,
  usedFor,
  usageRows,
  quotaBlocked,
} from 'nomad-ui/utils/quotas';

const POLL_MS = 30000;

/**
 * The quotas page: per quota, usage bars of every limited dimension, the
 * namespaces that use the quota, and the evaluations blocked by a quota
 * (they run again automatically when the quota frees up). Live from the
 * Quota and Evaluation topics.
 */
export default class QuotasList extends Component {
  @service token;
  @service eventStream;
  @service abilities;
  @service system;

  @tracked result = {};
  @tracked isLoading = true;

  get canWrite() {
    return this.abilities.can('write quota-spec');
  }

  get forbidden() {
    return !!this.result.forbidden;
  }

  get error() {
    return this.result.error;
  }

  get cards() {
    const r = this.result;
    const cards = [];
    for (const spec of r.specs || []) {
      const limit = limitFor(spec, this.system.ownRegion);
      if (!limit) continue;
      const usage = (r.usages || []).find((u) => u.Name === spec.Name);
      const rows = usageRows(limit, usedFor(usage, limit));
      cards.push({
        key: spec.Name,
        name: spec.Name,
        title: spec.Name,
        description: spec.Description,
        enforce: spec.Enforce,
        rows,
        nearlyFull: rows.some(
          (x) => x.state === 'nearly' || x.state === 'full'
        ),
        namespaces: (r.namespaces || [])
          .filter((n) => n.Quota === spec.Name)
          .map((n) => n.Name),
      });
    }
    return cards;
  }

  get specsWithoutLimit() {
    const shown = new Set(this.cards.map((c) => c.name));
    return (this.result.specs || [])
      .map((spec) => spec.Name)
      .filter((name) => !shown.has(name));
  }

  get blocked() {
    return quotaBlocked(this.result.evaluations).map((e) => ({
      ...e,
      jobRouteId: `${e.JobID}@${e.Namespace || 'default'}`,
      since: e.CreateTime ? new Date(e.CreateTime / 1e6) : null,
      dimensionText: e.dimensions.join(', ') || 'unknown',
    }));
  }

  blockedColumns = [
    { key: 'job', label: 'Job' },
    { key: 'quota', label: 'Quota' },
    { key: 'exhausted', label: 'Exhausted' },
    { key: 'since', label: 'Waiting since' },
  ];

  async optional(promise) {
    try {
      return (await promise).body;
    } catch (e) {
      return null;
    }
  }

  async fetch() {
    const result = {};
    try {
      const [specs, usages] = await Promise.all([
        listQuotas(this.token),
        listUsages(this.token),
      ]);
      result.specs = specs.body || [];
      result.usages = usages.body || [];
      result.index = Math.max(specs.index, usages.index);
    } catch (e) {
      if (e.status === 403) result.forbidden = true;
      else result.error = errorMessage(e);
      return result;
    }
    const [namespaces, evaluations] = await Promise.all([
      this.optional(apiRequest(this.token, '/v1/namespaces')),
      this.optional(
        apiRequest(this.token, '/v1/evaluations', {
          params: {
            namespace: '*',
            filter: 'Status == "blocked" and QuotaLimitReached != ""',
          },
        })
      ),
    ]);
    result.namespaces = namespaces || [];
    result.evaluations = evaluations || [];
    return result;
  }

  async load() {
    const result = await this.fetch();
    if (this.isDestroying || this.isDestroyed) return result;
    this.result = result;
    this.isLoading = false;
    return result;
  }

  live = modifier(() => {
    waitForPromise(Promise.resolve().then(() => this.load()));
    let timer = null;
    const unsubscribe = this.eventStream.subscribe({
      topics: ['Quota', 'Evaluation'],
      onEvents: () => {
        if (timer) return;
        timer = setTimeout(() => {
          timer = null;
          waitForPromise(this.load());
        }, 1000);
      },
      onResync: async () => (await this.load())?.index || 0,
    });
    let poll = null;
    if (config.environment !== 'test') {
      poll = setInterval(() => {
        if (this.eventStream.stateFor('*') !== 'open')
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
