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
 * Deployments across jobs, newest first.
 */
export default class DeploymentsList extends Component {
  @service token;
  @service frame;
  @service eventStream;

  @tracked result = {};
  @tracked isLoading = true;
  @tracked showAll = false;

  get namespace() {
    return this.frame.namespace || '*';
  }

  get scopeLabel() {
    return this.namespace === '*'
      ? 'All namespaces'
      : `Namespace ${this.namespace}`;
  }

  get all() {
    return (this.result.deployments || [])
      .map((d) => ({
        ...d,
        shortId: d.ID.split('-')[0],
        jobRouteId: `${d.JobID}@${d.Namespace || 'default'}`,
        isActive: ACTIVE.includes(d.Status),
        waitsForApproval: waitsForApproval(d.Status, deploymentGate(d)),
        progress: progressSegments(d),
      }))
      .sort((a, b) => (b.CreateIndex || 0) - (a.CreateIndex || 0));
  }

  get rows() {
    return this.showAll ? this.all : this.all.filter((d) => d.isActive);
  }

  columns = [
    { key: 'JobID', label: 'Job', sortable: true, hideable: false },
    { key: 'JobVersion', label: 'Version', sortable: true },
    { key: 'Status', label: 'Status', sortable: true },
    { key: 'progress.healthy', label: 'Healthy', sortable: true },
    { key: 'StatusDescription', label: 'Description' },
  ];

  // Newest first until the user sorts by a column.
  list = new LocalList({
    sortBy: 'CreateIndex',
    sortDescending: true,
    searchProps: ['JobID', 'Namespace', 'Status'],
  });

  get tableRows() {
    return this.list.rows(this.rows);
  }

  get error() {
    return this.result.error;
  }

  async fetch() {
    try {
      const { body, index } = await listDeployments(this.token, this.namespace);
      return { deployments: body || [], index };
    } catch (e) {
      return {
        deployments: [],
        error:
          e.status === 403
            ? 'Your token cannot read the deployments here (read-job is needed).'
            : errorMessage(e),
      };
    }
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
      topics: ['Deployment'],
      namespace,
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

  @action
  setShowAll(value) {
    this.showAll = value;
  }
}
