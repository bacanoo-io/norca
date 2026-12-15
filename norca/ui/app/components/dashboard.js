/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Component from '@glimmer/component';
import { tracked } from '@glimmer/tracking';
import { inject as service } from '@ember/service';
import { action } from '@ember/object';
import { modifier } from 'ember-modifier';
import { waitForPromise } from '@ember/test-waiters';
import config from 'nomad-ui/config/environment';
import {
  fetchRegionSummary,
  unreachableRegion,
  buildWarnings,
} from 'nomad-ui/utils/dashboard-data';
import { summarizeEvent } from 'nomad-ui/utils/event-summary';

const TOPICS = ['Job', 'Deployment', 'Evaluation', 'Allocation', 'Node'];
const REFRESH_DEBOUNCE_MS = 1000;
const FALLBACK_POLL_MS = 30000;

/**
 * The overview landing page: health numbers of the region, warnings with
 * what to do, deployments in progress and the latest events. It loads the
 * summary once and then refreshes it when the event stream reports a change
 * (debounced); while the stream is not connected it polls.
 */
export default class Dashboard extends Component {
  @service token;
  @service frame;
  @service eventStream;
  @service abilities;
  @service system;

  @tracked summary = null;
  @tracked isLoading = true;
  @tracked loadedAt = null;

  refreshTimer = null;
  pollTimer = null;

  get namespace() {
    return this.frame.namespace;
  }

  get scopeLabel() {
    return this.namespace === '*'
      ? 'All namespaces'
      : `Namespace ${this.namespace}`;
  }

  get hasAllocations() {
    const a = this.totals.allocations;
    return a.running + a.pending + a.failed + a.lost + a.complete > 0;
  }

  get totals() {
    const s = this.summary;
    return {
      runningDeployments: s?.runningDeployments.length || 0,
      blockedEvaluations: s?.blockedEvaluations.length || 0,
      failedAllocations: s ? s.allocations.failed + s.allocations.lost : 0,
      clientsReady: s?.clients.ready || 0,
      clientsTotal: s?.clients.total || 0,
      allocations: s?.allocations || {
        running: 0,
        pending: 0,
        failed: 0,
        lost: 0,
        complete: 0,
      },
    };
  }

  // The health of the region: leader, servers, seal, last backup and the
  // allocations, from the summary the dashboard loads.
  get health() {
    const s = this.summary;
    if (!s) return null;
    const region = this.system.ownRegion;
    return {
      ...s,
      title: region ? `Region ${region}` : 'Region',
      failedTotal: s.allocations.failed + s.allocations.lost,
      healthy:
        !s.error &&
        !!s.leader &&
        s.servers.alive === s.servers.total &&
        !s.clients.down &&
        !s.seal?.sealed &&
        !s.seal?.needsRecovery &&
        !s.backup?.overdue,
      allocationSegments: [
        { label: 'running', value: s.allocations.running, color: 'green' },
        { label: 'pending', value: s.allocations.pending, color: 'azure' },
        {
          label: 'failed',
          value: s.allocations.failed + s.allocations.lost,
          color: 'red',
        },
      ],
    };
  }

  get warnings() {
    return this.summary ? buildWarnings(this.summary) : [];
  }

  get deployments() {
    return (this.summary?.runningDeployments || [])
      .slice()
      .sort((a, b) => (b.ModifyIndex || 0) - (a.ModifyIndex || 0))
      .map((d) => ({
        ...d,
        jobRouteId: `${d.JobID}@${d.Namespace || 'default'}`,
        segments: [
          { label: 'healthy', value: d.progress.healthy, color: 'green' },
          { label: 'unhealthy', value: d.progress.unhealthy, color: 'red' },
          {
            label: 'remaining',
            value: Math.max(
              0,
              d.progress.desired - d.progress.healthy - d.progress.unhealthy
            ),
            color: 'secondary',
          },
        ],
      }));
  }

  get events() {
    return this.eventStream.recentEvents.slice(0, 8).map((event) => {
      const item = summarizeEvent(event);
      return { ...item, time: `#${item.index}` };
    });
  }

  get streamState() {
    return this.eventStream.stateFor(this.namespace) === 'open'
      ? 'open'
      : this.eventStream.stateFor(this.namespace) === 'forbidden'
      ? 'forbidden'
      : 'connecting';
  }

  get allocationChart() {
    const a = this.totals.allocations;
    return {
      tooltip: { trigger: 'item' },
      legend: { bottom: 0, icon: 'circle' },
      series: [
        {
          type: 'pie',
          radius: ['55%', '80%'],
          center: ['50%', '45%'],
          avoidLabelOverlap: true,
          label: { show: false },
          data: [
            { name: 'Running', value: a.running },
            { name: 'Pending', value: a.pending },
            { name: 'Failed', value: a.failed },
            { name: 'Lost', value: a.lost },
            { name: 'Complete', value: a.complete },
          ],
        },
      ],
    };
  }

  get allocationSummaryText() {
    const a = this.totals.allocations;
    return `${a.running} running, ${a.pending} pending, ${a.failed} failed, ${a.lost} lost, ${a.complete} complete`;
  }

  request = (url) => this.token.authorizedRawRequest(url);

  async loadMembers() {
    try {
      const response = await this.request('/v1/agent/members');
      if (!response.ok) return [];
      const json = await response.json();
      return json.Members || [];
    } catch (e) {
      return [];
    }
  }

  @action
  async load() {
    this.isLoading = !this.summary;
    const members = await this.loadMembers();
    let summary;
    try {
      summary = await fetchRegionSummary(this.request, {
        namespace: this.namespace,
        members,
        region: this.system.ownRegion,
      });
    } catch (e) {
      summary = unreachableRegion(e);
    }
    if (this.isDestroying || this.isDestroyed) return summary;
    this.summary = summary;
    this.isLoading = false;
    this.loadedAt = new Date();
    return summary;
  }

  scheduleRefresh() {
    if (this.refreshTimer) return;
    this.refreshTimer = setTimeout(() => {
      this.refreshTimer = null;
      waitForPromise(this.load());
    }, REFRESH_DEBOUNCE_MS);
  }

  // Loads the data and subscribes to the event stream; runs again when the
  // namespace scope changes.
  live = modifier((element, [namespace]) => {
    // Deferred: tracked state must not change while the modifier installs.
    waitForPromise(Promise.resolve().then(() => this.load()));

    const unsubscribe = this.eventStream.subscribe({
      topics: TOPICS,
      namespace,
      replay: true,
      onEvents: () => this.scheduleRefresh(),
      onResync: async () => (await this.load())?.index || 0,
    });

    if (config.environment !== 'test') {
      this.pollTimer = setInterval(() => {
        if (this.streamState !== 'open') waitForPromise(this.load());
      }, FALLBACK_POLL_MS);
    }

    return () => {
      unsubscribe();
      clearInterval(this.pollTimer);
      clearTimeout(this.refreshTimer);
      this.refreshTimer = null;
    };
  });
}
