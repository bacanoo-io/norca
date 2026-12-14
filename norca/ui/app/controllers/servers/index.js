/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { alias } from '@ember/object/computed';
import Controller, { inject as controller } from '@ember/controller';
import { action } from '@ember/object';
import { inject as service } from '@ember/service';
import { tracked } from '@glimmer/tracking';
import { waitForPromise } from '@ember/test-waiters';
import Sortable from 'nomad-ui/mixins/sortable';
import WithListActions from 'nomad-ui/mixins/with-list-actions';
import { fetchRegionServers, membersOf } from 'nomad-ui/utils/servers-data';

export default class IndexController extends Controller.extend(
  Sortable,
  WithListActions
) {
  @service router;
  @service token;

  @controller('servers') serversController;
  @alias('serversController.isForbidden') isForbidden;

  @alias('model.nodes') nodes;
  @alias('model.agents') agents;

  queryParams = [
    {
      currentPage: 'page',
    },
    {
      sortProperty: 'sort',
    },
    {
      sortDescending: 'desc',
    },
  ];

  currentPage = 1;
  pageSize = 8;

  sortProperty = 'isLeader';
  sortDescending = true;

  @alias('agents') listToSort;
  @alias('listSorted') sortedAgents;

  columns = [
    { key: 'name', label: 'Name', sortable: true, hideable: false },
    { key: 'status', label: 'Status', sortable: true },
    { key: 'isLeader', label: 'Role', sortable: true },
    { key: 'address', label: 'Address', sortable: true },
    { key: 'serfPort', label: 'Port', sortable: true },
    { key: 'datacenter', label: 'Datacenter', sortable: true },
    { key: 'raft', label: 'Raft' },
    { key: 'version', label: 'Version', sortable: true },
  ];

  /** The leader and the Raft peers of the region (see utils/servers-data). */
  @tracked summary = null;
  @tracked summaryLoading = false;

  // Whether the server leads the region: the leader is known from the
  // summary; until then from the agent store.
  isLeader = (agent) => {
    if (this.summary?.reachable) return this.summary.leader === agent.rpcAddr;
    return agent.isLeader;
  };

  raftPeerOf = (agent) => {
    return this.summary?.raft?.byAddress?.[agent.rpcAddr] || null;
  };

  async loadSummary() {
    this.summaryLoading = true;
    try {
      const members = membersOf(this.agents?.toArray?.() || []);
      const request = (url) => this.token.authorizedRawRequest(url);
      this.summary = await fetchRegionServers(request, { members });
    } finally {
      this.summaryLoading = false;
    }
  }

  @action
  refreshSummary() {
    return waitForPromise(this.loadSummary());
  }

  @action
  gotoServer(agent) {
    this.router.transitionTo('servers.server', agent.id);
  }
}
