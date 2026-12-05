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
import { errorMessage } from 'nomad-ui/utils/norca-api';
import {
  listDeployments,
  progressSegments,
  deploymentGate,
  waitsForApproval,
  ACTIVE,
} from 'nomad-ui/utils/deployments';
import LocalList from 'nomad-ui/utils/local-list';

const POLL_MS = 30000;

/**
 * Deployments across jobs and the regions in scope, newest first.
 */
export default class DeploymentsList extends Component {
  @service token;
  @service frame;
  @service eventStream;

  @tracked regions = [];
  @tracked isLoading = true;
  @tracked showAll = false;

  get scopedRegions() {
    return this.frame.scopedRegions;
  }

  get namespace() {
    return this.frame.namespace || '*';
  }

  get isAllRegions() {
    return this.scopedRegions.length > 1;
  }

  get scopeLabel() {
    const region = this.isAllRegions
      ? 'All regions'
      : this.scopedRegions[0] || 'Local region';
    const ns =
      this.namespace === '*' ? 'all namespaces' : `namespace ${this.namespace}`;
    return `${region}, ${ns}`;
  }

  get all() {
    return this.regions
      .flatMap((r) =>
        (r.deployments || []).map((d) => ({
          ...d,
          region: r.region,
          shortId: d.ID.split('-')[0],
          jobRouteId: `${d.JobID}@${d.Namespace || 'default'}`,
          isActive: ACTIVE.includes(d.Status),
          waitsForApproval: waitsForApproval(d.Status, deploymentGate(d)),
          progress: progressSegments(d),
        }))
      )
      .sort((a, b) => (b.CreateIndex || 0) - (a.CreateIndex || 0));
  }

  get rows() {
    return this.showAll ? this.all : this.all.filter((d) => d.isActive);
  }

  get columns() {
    const columns = [
      { key: 'JobID', label: 'Job', sortable: true, hideable: false },
      { key: 'JobVersion', label: 'Version', sortable: true },
    ];
    if (this.isAllRegions)
      columns.push({ key: 'region', label: 'Region', sortable: true });
    columns.push(
      { key: 'Status', label: 'Status', sortable: true },
      { key: 'progress.healthy', label: 'Healthy', sortable: true },
      { key: 'StatusDescription', label: 'Description' }
    );
    return columns;
  }

  // Newest first until the user sorts by a column.
  list = new LocalList({
    sortBy: 'CreateIndex',
    sortDescending: true,
    searchProps: ['JobID', 'Namespace', 'Status', 'region'],
  });

  get tableRows() {
    return this.list.rows(this.rows);
  }

  get errors() {
    return this.regions.filter((r) => r.error);
  }

  async loadRegion(region) {
    try {
      const { body, index } = await listDeployments(
        this.token,
        region,
        this.namespace
      );
      return { region, deployments: body || [], index };
    } catch (e) {
      return {
        region,
        deployments: [],
        error:
          e.status === 403
            ? 'Your token cannot read the deployments here (read-job is needed).'
            : errorMessage(e),
      };
    }
  }

  async load() {
    const regions = await Promise.all(
      this.scopedRegions.map((r) => this.loadRegion(r))
    );
    if (this.isDestroying || this.isDestroyed) return;
    this.regions = regions;
    this.isLoading = false;
  }

  async refreshRegion(region) {
    const fresh = await this.loadRegion(region);
    if (this.isDestroying || this.isDestroyed) return fresh;
    this.regions = this.regions.map((r) => (r.region === region ? fresh : r));
    return fresh;
  }

  setup = modifier((element, [regions, namespace]) => {
    waitForPromise(Promise.resolve().then(() => this.load()));
    const timers = new Map();
    const unsubscribers = regions.map((region) =>
      this.eventStream.subscribe({
        topics: ['Deployment'],
        region,
        namespace,
        onEvents: () => {
          if (timers.has(region)) return;
          timers.set(
            region,
            setTimeout(() => {
              timers.delete(region);
              waitForPromise(this.refreshRegion(region));
            }, 1000)
          );
        },
        onResync: async () => (await this.refreshRegion(region))?.index || 0,
      })
    );
    let poll = null;
    if (config.environment !== 'test') {
      poll = setInterval(() => {
        if (
          regions.some(
            (r) => this.eventStream.stateFor(r, namespace) !== 'open'
          )
        )
          waitForPromise(this.load());
      }, POLL_MS);
    }
    return () => {
      unsubscribers.forEach((u) => u());
      timers.forEach((t) => clearTimeout(t));
      clearInterval(poll);
    };
  });

  @action
  setShowAll(value) {
    this.showAll = value;
  }
}
