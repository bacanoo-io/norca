/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { tracked } from '@glimmer/tracking';
import { task } from 'ember-concurrency';
import { waitForPromise } from '@ember/test-waiters';
import MetricsComponent from 'nomad-ui/utils/metrics-component';
import { points, MetricsForbidden } from 'nomad-ui/utils/metrics-history';
import { seriesParams } from 'nomad-ui/utils/check-series';

const SCALING = {
  desired: 'norca.scaling.desired',
  running: 'norca.scaling.running',
  held: 'norca.scaling.held',
};

// The step of a history when it does not say (the sample interval of the
// store).
const DEFAULT_STEP_MS = 30e3;

// A stretch with no points longer than this many steps is a gap.
const GAP_STEPS = 2;

/**
 * heldBands turns the points of the hold series into bands, one per run of
 * points that were held (1 at some time of the point, so a bucket of a
 * downsampled history that was held at all counts).
 *
 * `held` maps a reason to its points ([{Time, Avg, Max}], oldest first). A
 * band starts at the time of its first held point and ends at the time of
 * the first point after it that was not held. The leader writes that 0 once
 * after the hold ends, but a leader change can end the series without it, so
 * a band with no 0 after it ends one interval after its last held point (not
 * past `to`, the end of the range). A held point more than two intervals
 * after the previous one starts another band: the points between are
 * missing.
 *
 * Returns [{from, to, reason}] in ms, ordered by reason, then time.
 */
export function heldBands(held, { intervalMs = DEFAULT_STEP_MS, to } = {}) {
  const bands = [];
  const end = (lastHeld) => {
    const at = lastHeld + intervalMs;
    return to === undefined ? at : Math.min(at, Math.max(to, lastHeld));
  };
  Object.keys(held || {}).forEach((reason) => {
    let from = null;
    let last = null;
    (held[reason] || []).forEach((p) => {
      const time = Date.parse(p.Time);
      const isHeld = Math.max(p.Avg ?? 0, p.Max ?? 0) > 0;
      if (from !== null && !isHeld) {
        // A 0 that comes after a gap says nothing about the gap.
        const closed =
          time - last > GAP_STEPS * intervalMs
            ? Math.min(time, end(last))
            : time;
        bands.push({ from, to: closed, reason });
        from = null;
      } else if (from !== null && time - last > GAP_STEPS * intervalMs) {
        bands.push({ from, to: end(last), reason });
        from = null;
      }
      if (isHeld) {
        if (from === null) from = time;
        last = time;
      }
    });
    if (from !== null) bands.push({ from, to: end(last), reason });
  });
  return bands;
}

const HTML_ESCAPES = {
  '&': '&amp;',
  '<': '&lt;',
  '>': '&gt;',
  '"': '&quot;',
  "'": '&#39;',
};

/**
 * heldTooltip is the tooltip text of a held band: ECharts shows it as HTML,
 * and the reason is data of the API, so it is escaped.
 */
export function heldTooltip(reason) {
  return `held: ${`${reason}`.replace(/[&<>"']/g, (c) => HTML_ESCAPES[c])}`;
}

/**
 * withGaps returns the [time, value] pairs of a history, with a null value
 * after the last point before a stretch of more than two steps without
 * points: a count that was not known is a gap in the line, not a zero.
 */
export function withGaps(history, stepMs = DEFAULT_STEP_MS) {
  const out = [];
  let previous = null;
  points(history).forEach(([time, value]) => {
    if (previous !== null && time - previous > GAP_STEPS * stepMs) {
      out.push([previous + stepMs, null]);
    }
    out.push([time, value]);
    previous = time;
  });
  return out;
}

const LOAD_NAMES = { cpu: 'CPU', memory: 'Memory' };

/**
 * The scaling of a scaled task group in one chart: the count it was asked to
 * have (desired) and the count that runs as steps, the load the checks read
 * on the right axis, and a shaded band for every time the policy was held,
 * with its reason. The card is left out for a group that is not scaled.
 *
 *   <Metrics::ScalingOverview @namespace="default" @job="api" @group="web"
 *     @policy="policy-id" @checkMetrics={{this.checkMetrics}} @range="24h" />
 *
 * The load is the first of @checkMetrics (store series, see checkSeries),
 * the CPU of the group without one. @object (see objectSeries) names the
 * custom object the policy scales: the counts and holds are the object's
 * series, and the load may be a value reported for it. A group page passes
 * @currentPolicy, the ID of the group's policy, instead of @policy: the
 * series are those of that policy, and a failure leaves the card out as
 * without a policy.
 */
export default class MetricsScalingOverview extends MetricsComponent {
  @tracked history = {};
  @tracked held = {};
  @tracked state = 'loading'; // loading, ready, hidden, error
  @tracked error = null;
  @tracked loadedAt = Date.now();

  constructor() {
    super(...arguments);
    if (this.args.range) this.range = this.args.range;
    waitForPromise(this.load.perform().catch(() => {}));
  }

  get isShown() {
    return this.state === 'ready' || this.state === 'error';
  }

  get loadMetric() {
    return (this.args.checkMetrics || [])[0] || 'norca.group.cpu';
  }

  get loadName() {
    const name = this.loadMetric.replace(/^norca\.(group|object)\./, '');
    return LOAD_NAMES[name] || name;
  }

  get loadUnit() {
    return LOAD_NAMES[this.loadMetric.replace(/^norca\.group\./, '')]
      ? '%'
      : '';
  }

  // The scaling series of the group, or of the custom object of @object: the
  // labels of the policy's desired series and the reasons it was held for.
  // The policy is @policy, else the current policy of the group
  // (@currentPolicy): the series of a policy the group had before (a job
  // purged and registered again) stay in the store for its retention.
  target(series) {
    const { namespace, job, group, object } = this.args;
    const policy = this.args.policy || this.args.currentPolicy;
    const ofTarget = object
      ? (g) => g.Labels.kind === object.kind && g.Labels.name === object.name
      : (g) => !g.Labels.kind;
    const mine = (series.Gauges || []).filter(
      (g) =>
        g.Metric.startsWith('norca.scaling.') &&
        g.Labels.ns === namespace &&
        g.Labels.job === job &&
        g.Labels.group === group &&
        ofTarget(g) &&
        (!policy || g.Labels.policy === policy)
    );
    const desired = mine.find((g) => g.Metric === SCALING.desired);
    if (!desired) return null;
    const { kind, name, policy: id } = desired.Labels;
    const reasons = mine
      .filter(
        (g) =>
          g.Metric === SCALING.held &&
          g.Labels.policy === id &&
          g.Labels.kind === kind &&
          g.Labels.name === name
      )
      .map((g) => g.Labels.reason);
    return {
      labels: {
        ns: namespace,
        job,
        group,
        policy: id,
        kind: kind || '',
        name: name || '',
      },
      reasons: [...new Set(reasons)].sort(),
    };
  }

  @task({ restartable: true })
  *load() {
    const range = this.selectedRange;
    const { namespace, job, group } = this.args;
    // A failure shows only once the group is known to be scaled: without a
    // policy the series list says so, and the usage history shows its own
    // failure of the same request.
    let known = Boolean(this.args.policy);
    try {
      const series = yield this.fetch('series');
      const entry = (series.Groups || []).find(
        (g) => g.Namespace === namespace && g.JobID === job && g.Group === group
      );
      const target = series.Enabled ? this.target(series) : null;
      if (!target || !(entry?.Scaled || this.args.policy)) {
        this.state = 'hidden';
        return;
      }
      known = true;
      const base = { from: range.from, max_points: 240 };
      const [desired, running, load, ...holds] = yield Promise.all([
        this.fetch('history', {
          ...base,
          ...target.labels,
          metric: SCALING.desired,
        }),
        this.fetch('history', {
          ...base,
          ...target.labels,
          metric: SCALING.running,
        }),
        this.fetch('history', {
          ...base,
          ...seriesParams(this.loadMetric, {
            namespace,
            job,
            group,
            object: this.args.object,
          }),
        }),
        ...target.reasons.map((reason) =>
          this.fetch('history', {
            ...base,
            ...target.labels,
            reason,
            metric: SCALING.held,
          })
        ),
      ]);
      this.history = { desired, running, load };
      this.held = Object.fromEntries(
        target.reasons.map((reason, i) => [reason, holds[i]])
      );
      this.loadedAt = Date.now();
      this.state = 'ready';
    } catch (e) {
      // A token that may not read the metrics leaves the card out.
      if (e instanceof MetricsForbidden || !known) {
        this.state = 'hidden';
        return;
      }
      this.state = 'error';
      this.error = e.message;
    }
  }

  get stepMs() {
    const step = (this.history.desired?.Step || 0) / 1e6;
    return step > 0 ? step : DEFAULT_STEP_MS;
  }

  get bands() {
    const held = {};
    Object.entries(this.held).forEach(([reason, history]) => {
      held[reason] = history?.Points || [];
    });
    return heldBands(held, { intervalMs: this.stepMs, to: this.loadedAt });
  }

  get bandItems() {
    const time = (ms) => new Date(ms).toLocaleTimeString();
    return this.bands.map((b) => ({
      reason: b.reason,
      text: `held: ${b.reason}, ${time(b.from)} to ${time(b.to)}`,
    }));
  }

  get isEmpty() {
    const h = this.history;
    return !(h.desired?.Points?.length || h.running?.Points?.length);
  }

  get option() {
    const h = this.history;
    const step = this.stepMs;
    const unit = this.loadUnit;
    return {
      animation: false,
      legend: { bottom: 0, icon: 'roundRect' },
      tooltip: { trigger: 'axis' },
      grid: { left: 8, right: 8, top: 16, bottom: 32, containLabel: true },
      xAxis: { type: 'time', axisLabel: { hideOverlap: true } },
      yAxis: [
        { type: 'value', min: 0, minInterval: 1 },
        {
          type: 'value',
          min: 0,
          splitLine: { show: false },
          axisLabel: { formatter: `{value}${unit}` },
        },
      ],
      series: [
        {
          name: 'Desired',
          type: 'line',
          step: 'end',
          showSymbol: false,
          lineStyle: { width: 2, type: 'dashed' },
          data: withGaps(h.desired, step),
        },
        {
          name: 'Running',
          type: 'line',
          step: 'end',
          showSymbol: false,
          lineStyle: { width: 2 },
          data: withGaps(h.running, step),
          markArea: this.bands.length
            ? {
                silent: false,
                label: { show: false },
                itemStyle: { color: 'rgba(247, 103, 7, 0.15)' },
                tooltip: { formatter: (p) => p.name },
                data: this.bands.map((b) => [
                  { name: heldTooltip(b.reason), xAxis: b.from },
                  { xAxis: b.to },
                ]),
              }
            : undefined,
        },
        {
          name: this.loadName,
          type: 'line',
          yAxisIndex: 1,
          showSymbol: false,
          lineStyle: { width: 1.5 },
          data: points(h.load),
        },
      ],
    };
  }

  get summaryText() {
    const last = (history) => {
      const list = points(history);
      return list.length ? list[list.length - 1][1] : '–';
    };
    const h = this.history;
    const held = this.bandItems.map((b) => b.text).join('; ');
    return `Latest: Desired ${last(h.desired)}, Running ${last(h.running)}, ${
      this.loadName
    } ${last(h.load)}${this.loadUnit}. ${held || 'Not held in the range.'}`;
  }
}
