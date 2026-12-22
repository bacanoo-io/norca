/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Component from '@glimmer/component';
import { tracked } from '@glimmer/tracking';
import { action } from '@ember/object';
import { inject as service } from '@ember/service';
import { task } from 'ember-concurrency';
import moment from 'moment';
import { fetchJSON, MetricsForbidden } from 'nomad-ui/utils/metrics-history';
import { durationText } from 'nomad-ui/utils/metrics-format';

const MODES = {
  off: { label: 'Off', color: 'secondary' },
  supervising: { label: 'Supervising', color: 'azure' },
  dry_run: { label: 'Dry run', color: 'yellow' },
  active: { label: 'Active', color: 'green' },
};

const SKIPS_SHOWN = 10;

const list = (items) => (Array.isArray(items) ? items : []);

// A zero Go time ("0001-01-01T00:00:00Z") is no time at all.
function realTime(value) {
  const time = value && moment(value);
  return time && time.isValid() && time.year() > 1 ? time : null;
}

const fixed = (value) => (Number(value) || 0).toFixed(2);

// A score change with its sign, as the CLI prints it; a value that rounds to
// zero is +0.00. An older server sends none.
function signed(value) {
  if (typeof value !== 'number') {
    return '–';
  }
  const text = value.toFixed(2);
  if (Number(text) === 0) {
    return '+0.00';
  }
  return value > 0 ? `+${text}` : text;
}

const shortId = (id) => (id || '').split('-')[0];

/**
 * The rebalancer of the region the agent serves: its mode and settings, and
 * what the last pass of the leader measured and decided (the fragmentation of
 * the node pools, the plans, the drains it started, the cooldowns, the
 * replacements that changed datacenter and the skips). It only shows; a move is made with the CLI. The route does not
 * block, so the card asks once on render and again on Refresh. Needs operator
 * read; without it the card is left out.
 *
 *   <Rebalancer::StatusCard class="mt-3" />
 */
export default class RebalancerStatusCard extends Component {
  @service token;

  @tracked status = null;
  @tracked state = 'loading'; // loading, ready, forbidden, error
  @tracked errorMessage = '';
  @tracked showAllSkips = false;

  constructor() {
    super(...arguments);
    this.load.perform();
  }

  @task({ restartable: true })
  *load() {
    try {
      this.status = yield fetchJSON(this.token, '/v1/operator/rebalancer');
      this.state = 'ready';
      this.errorMessage = '';
    } catch (e) {
      if (e instanceof MetricsForbidden) {
        this.state = 'forbidden';
      } else {
        this.state = 'error';
        this.errorMessage = e.message;
      }
    }
  }

  @action refresh() {
    this.load.perform();
  }

  @action toggleSkips() {
    this.showAllSkips = !this.showAllSkips;
  }

  get isShown() {
    return this.state !== 'forbidden';
  }

  get mode() {
    const mode = this.status?.Mode;
    return MODES[mode] || { label: mode || '–', color: 'secondary' };
  }

  get config() {
    return this.status?.Config || {};
  }

  get threshold() {
    return this.config.FragmentationThreshold;
  }

  get thresholdText() {
    return fixed(this.threshold);
  }

  get intervalText() {
    return durationText(this.config.Interval);
  }

  get pass() {
    return this.status?.LastPass || null;
  }

  get hasPass() {
    return !!realTime(this.pass?.Time);
  }

  get passAge() {
    return realTime(this.pass?.Time)?.fromNow() || '';
  }

  get passTitle() {
    return realTime(this.pass?.Time)?.format() || '';
  }

  get passDuration() {
    return durationText(this.pass?.Duration);
  }

  get passError() {
    return this.pass?.Error || '';
  }

  get fragmentation() {
    return list(this.pass?.Fragmentation).map((f) => ({
      pool: f.NodePool,
      datacenter: f.Datacenter,
      cpu: fixed(f.CPU),
      memory: fixed(f.Memory),
      max: fixed(f.Max),
      high: this.threshold > 0 && f.Max >= this.threshold,
    }));
  }

  get plans() {
    return list(this.pass?.Plans).map((p) => ({
      node: p.NodeName || p.NodeID,
      pool: p.NodePool,
      datacenter: p.Datacenter,
      scope: p.Scope,
      before: fixed(p.Before?.Max),
      after: fixed(p.After?.Max),
      improvement: fixed(p.Improvement),
      utilization: fixed(p.Utilization),
      score: signed(p.ScoreChange),
      moves: list(p.Moves).length,
    }));
  }

  get drains() {
    return list(this.pass?.Drains).map((d) => ({
      nodeId: d.NodeID,
      name: d.NodeName || d.NodeID,
      started: realTime(d.StartedAt)?.fromNow() || '–',
      // A drain without a requester is a drain of the loop, as in the CLI.
      requestedBy: d.RequestedBy || 'rebalancer',
      reason: d.Meta?.['norca.rebalance.reason'] || '–',
    }));
  }

  get cooldowns() {
    return list(this.pass?.Cooldowns).map((c) => {
      // Who made the drain the cooldown runs from. The node's own shutdown
      // drain never starts a cooldown: "node:<ID>" means it came after the
      // counted drain, whose start it carries. The bare node ID is an update
      // by the node of another caller's drain, shown as it is; no identity
      // (ACLs off, the anonymous token) is the dash.
      let by = c.DrainBy || '–';
      if (c.DrainBy && c.DrainBy === `node:${c.NodeID}`) {
        by = "an earlier drain (the node's shutdown drain came after it)";
      }
      return {
        nodeId: c.NodeID,
        name: c.NodeName || c.NodeID,
        until: realTime(c.Until)?.fromNow() || '–',
        by,
        backedOff: !!c.BackedOff,
        cancelReason: c.CancelReason || '',
      };
    });
  }

  get datacenterChanges() {
    return list(this.pass?.DatacenterChanges).map((c) => ({
      allocId: c.AllocID,
      alloc: shortId(c.AllocID),
      job: c.JobID,
      namespace: c.Namespace,
      nodeId: c.NodeID,
      node: c.NodeName || c.NodeID,
      datacenter: c.Datacenter,
      replacementAllocId: c.ReplacementAllocID,
      replacementAlloc: shortId(c.ReplacementAllocID),
      replacementNodeId: c.ReplacementNodeID,
      replacementNode: c.ReplacementNodeName || c.ReplacementNodeID,
      replacementDatacenter: c.ReplacementDatacenter,
    }));
  }

  get allSkips() {
    return list(this.pass?.Skips);
  }

  get skips() {
    const skips = this.showAllSkips
      ? this.allSkips
      : this.allSkips.slice(0, SKIPS_SHOWN);
    return skips.map((s) => ({
      node: s.NodeName || s.NodeID || '–',
      pool: s.NodePool || '–',
      datacenter: s.Datacenter || '–',
      kind: s.Kind,
      reason: s.Reason,
    }));
  }

  get canToggleSkips() {
    return this.allSkips.length > SKIPS_SHOWN;
  }

  get skipsDropped() {
    return this.pass?.SkipsDropped || 0;
  }
}
