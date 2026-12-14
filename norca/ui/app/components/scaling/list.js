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
import { errorMessage } from 'nomad-ui/utils/norca-api';
import {
  listPolicies,
  getPolicy,
  jobScale,
  eventItem,
  decisionItem,
  engineOf,
} from 'nomad-ui/utils/scaling';
import LocalList from 'nomad-ui/utils/local-list';

const POLL_MS = 30000;
const LIVE_LIMIT = 30;

/**
 * The scaling overview: every scaling policy of the namespaces in scope
 * with its engine (built-in or external), bounds, the current
 * count and the last decision, and a decision timeline from the scaling
 * events of the groups and the live decisions of the built-in engine.
 */
export default class ScalingList extends Component {
  @service token;
  @service frame;
  @service eventStream;

  @tracked result = {};
  @tracked live = [];
  @tracked isLoading = true;
  @tracked engineFilter = '';

  get namespace() {
    return this.frame.namespace || '*';
  }

  get scopeLabel() {
    return this.namespace === '*'
      ? 'All namespaces'
      : `Namespace ${this.namespace}`;
  }

  get engineOptions() {
    return [
      { value: '', label: 'All engines' },
      { value: 'builtin', label: 'Built-in' },
      { value: 'external', label: 'External' },
      { value: 'bounds', label: 'Bounds only' },
    ];
  }

  columns = [
    { key: 'target', label: 'Job / group', sortable: true, hideable: false },
    { key: 'engine', label: 'Engine', sortable: true },
    { key: 'Min', label: 'Min–max', sortable: true },
    { key: 'current', label: 'Current' },
    { key: 'lastTime', label: 'Last decision', sortable: true },
    { key: 'details', label: 'Policy', srOnly: true, hideable: false },
  ];

  list = new LocalList({
    sortBy: 'target',
    searchProps: ['target', 'namespace'],
  });

  get tableRows() {
    return this.list.rows(this.rows);
  }

  get rows() {
    return (this.result.rows || []).filter(
      (row) => !this.engineFilter || row.engine === this.engineFilter
    );
  }

  get forbidden() {
    return !!this.result.forbidden;
  }

  get error() {
    return this.result.error;
  }

  get timeline() {
    const persisted = this.result.events || [];
    return [...this.live, ...persisted]
      .sort((a, b) => b.timestamp - a.timestamp)
      .slice(0, 25);
  }

  get counts() {
    const rows = this.result.rows || [];
    return {
      builtin: rows.filter((r) => r.engine === 'builtin').length,
      external: rows.filter((r) => r.engine === 'external').length,
      disabled: rows.filter((r) => !r.Enabled).length,
    };
  }

  async fetch() {
    const result = { rows: [], events: [] };
    let stubs;
    let builtin;
    try {
      const [all, b] = await Promise.all([
        listPolicies(this.token, { namespace: this.namespace }),
        listPolicies(this.token, {
          namespace: this.namespace,
          engine: 'builtin',
        }),
      ]);
      stubs = all.body || [];
      builtin = new Set((b.body || []).map((p) => p.ID));
      result.index = all.index;
    } catch (e) {
      if (e.status === 403) result.forbidden = true;
      else result.error = errorMessage(e);
      return result;
    }

    const jobs = new Map();
    for (const s of stubs) {
      const key = `${s.Target?.Namespace || 'default'}/${s.Target?.Job}`;
      if (!jobs.has(key)) jobs.set(key, s.Target);
    }
    const scales = new Map();
    await Promise.all([
      ...[...jobs.entries()].map(async ([key, target]) => {
        try {
          const { body } = await jobScale(
            this.token,
            target.Job,
            target.Namespace || 'default'
          );
          scales.set(key, body);
        } catch (e) {
          scales.set(key, null);
        }
      }),
    ]);
    const details = await Promise.all(
      stubs.map(async (s) => {
        try {
          const { body } = await getPolicy(
            this.token,
            s.ID,
            s.Target?.Namespace || 'default'
          );
          return body;
        } catch (e) {
          return s;
        }
      })
    );

    result.rows = details.map((p) => {
      const t = p.Target || {};
      const ns = t.Namespace || 'default';
      const scale = scales.get(`${ns}/${t.Job}`);
      const group = scale?.TaskGroups?.[t.Group];
      const ctx = { job: t.Job, group: t.Group, namespace: ns };
      const events = (group?.Events || []).map((e) => eventItem(e, ctx));
      result.events.push(...events);
      const last = events.find((e) => e.count !== null) || events[0];
      return {
        ...p,
        namespace: ns,
        jobRouteId: `${t.Job}@${ns}`,
        engine: engineOf(p, builtin.has(p.ID)),
        bounds: p.Min !== undefined ? `${p.Min}–${p.Max}` : '–',
        current: group ? `${group.Running} of ${group.Desired}` : '–',
        last,
        target: `${t.Job} / ${t.Group}`,
        lastTime: last?.timestamp,
      };
    });
    return result;
  }

  async load() {
    const result = await this.fetch();
    if (this.isDestroying || this.isDestroyed) return result;
    this.result = result;
    this.isLoading = false;
    return result;
  }

  setup = modifier((element, [namespace]) => {
    waitForPromise(Promise.resolve().then(() => this.load()));
    let timer = null;
    const unsubscribe = this.eventStream.subscribe({
      topics: ['Scaling', 'Job'],
      namespace,
      onEvents: (events) => {
        const decisions = events
          .filter((e) => e.Topic === 'Scaling')
          .map(decisionItem);
        if (decisions.length)
          this.live = [...decisions.reverse(), ...this.live].slice(
            0,
            LIVE_LIMIT
          );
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

  setEngine = (value) => {
    this.engineFilter = value;
  };
}
