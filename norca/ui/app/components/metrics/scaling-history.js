/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { tracked } from '@glimmer/tracking';
import { task } from 'ember-concurrency';
import MetricsComponent from 'nomad-ui/utils/metrics-component';
import { points, MetricsForbidden } from 'nomad-ui/utils/metrics-history';
import { seriesParams } from 'nomad-ui/utils/check-series';

/**
 * The CPU and memory use of the target group of a scaling policy, in percent
 * of the allocation, against its running allocations: whether the scaling
 * relieved the load.
 *
 * With @checkMetrics (store series, see checkSeries) the series the checks
 * of the policy read are drawn too, on an axis of their own; @object (see
 * objectSeries) names the custom object whose reported values are among
 * them.
 *
 *   <Metrics::ScalingHistory @namespace="default" @job="api" @group="web" />
 */
export default class MetricsScalingHistory extends MetricsComponent {
  @tracked history = {};
  @tracked state = 'loading'; // loading, ready, disabled, forbidden, error
  @tracked error = null;
  @tracked checked = [];

  // The store series the checks of the policy read, less the usage series
  // this chart draws anyway.
  get checkMetrics() {
    const drawn = ['norca.group.cpu', 'norca.group.memory'];
    return [...new Set(this.args.checkMetrics || [])].filter(
      (metric) => !drawn.includes(metric)
    );
  }

  constructor() {
    super(...arguments);
    this.load.perform();
  }

  @task({ restartable: true })
  *load() {
    const { namespace, job, group, object } = this.args;
    const range = { from: this.selectedRange.from, max_points: 240 };
    try {
      const checks = this.checkMetrics;
      const [cpu, memory, running, ...checked] = yield Promise.all(
        [
          'norca.group.cpu',
          'norca.group.memory',
          'norca.group.allocs_running',
          ...checks,
        ].map((metric) =>
          this.fetch('history', {
            ...range,
            ...seriesParams(metric, { namespace, job, group, object }),
          })
        )
      );
      if (!cpu.Enabled) {
        this.state = 'disabled';
        return;
      }
      this.history = { cpu, memory, running };
      // The names of the queries: in the policy of a custom object the
      // values of the group are group.x, those of the object reported.x.
      this.checked = checks.map((metric, i) => ({
        metric,
        name: metric.startsWith('norca.object.')
          ? metric.slice('norca.object.'.length)
          : metric.replace(/^norca\.group\./, object ? 'group.' : ''),
        history: checked[i],
      }));
      this.state = 'ready';
    } catch (e) {
      this.state = e instanceof MetricsForbidden ? 'forbidden' : 'error';
      this.error = e.message;
    }
  }

  get isEmpty() {
    const h = this.history;
    return !(h.cpu?.Points?.length || h.running?.Points?.length);
  }

  get option() {
    const h = this.history;
    return {
      animation: false,
      legend: { bottom: 0, icon: 'roundRect' },
      tooltip: { trigger: 'axis' },
      grid: { left: 8, right: 8, top: 16, bottom: 32, containLabel: true },
      xAxis: { type: 'time', axisLabel: { hideOverlap: true } },
      yAxis: [
        { type: 'value', min: 0, axisLabel: { formatter: '{value}%' } },
        {
          type: 'value',
          min: 0,
          minInterval: 1,
          splitLine: { show: false },
        },
        // The values of the checks have their own unit.
        ...(this.checked.length
          ? [{ type: 'value', splitLine: { show: false }, offset: 48 }]
          : []),
      ],
      series: [
        {
          name: 'CPU',
          type: 'line',
          showSymbol: false,
          lineStyle: { width: 1.5 },
          data: points(h.cpu),
        },
        {
          name: 'Memory',
          type: 'line',
          showSymbol: false,
          lineStyle: { width: 1.5 },
          data: points(h.memory),
        },
        {
          name: 'Running allocations',
          type: 'line',
          step: 'end',
          yAxisIndex: 1,
          showSymbol: false,
          lineStyle: { width: 2 },
          data: points(h.running),
        },
        ...this.checked.map((c) => ({
          name: `Check: ${c.name}`,
          type: 'line',
          yAxisIndex: 2,
          showSymbol: false,
          lineStyle: { width: 1.5, type: 'dashed' },
          data: points(c.history),
        })),
      ],
    };
  }

  get summaryText() {
    const last = (list) => (list.length ? list[list.length - 1][1] : 0);
    return `Latest: CPU ${last(points(this.history.cpu))}%, memory ${last(
      points(this.history.memory)
    )}% of the allocation, ${last(
      points(this.history.running)
    )} running allocations.${this.checked
      .map((c) => ` Check ${c.name}: ${last(points(c.history))}.`)
      .join('')}`;
  }
}
