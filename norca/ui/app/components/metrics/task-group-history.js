/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { tracked } from '@glimmer/tracking';
import { task } from 'ember-concurrency';
import MetricsComponent from 'nomad-ui/utils/metrics-component';
import {
  points,
  recommend,
  MetricsForbidden,
} from 'nomad-ui/utils/metrics-history';
import {
  formatScheduledBytes,
  formatScheduledHertz,
} from 'nomad-ui/utils/units';

const METRICS = {
  cpu: 'norca.group.cpu_mhz',
  throttled: 'norca.group.cpu_throttled',
  memory: 'norca.group.memory_mb',
  cache: 'norca.group.memory_cache_mb',
  swap: 'norca.group.memory_swap_mb',
  oom: 'norca.group.oom_kills',
  restarts: 'norca.group.restarts',
  running: 'norca.group.allocs_running',
  starting: 'norca.group.allocs_starting',
  failed: 'norca.group.allocs_failed',
  lost: 'norca.group.allocs_lost',
};

const ALLOC_STATES = [
  ['running', 'Running'],
  ['starting', 'Starting'],
  ['failed', 'Failed'],
  ['lost', 'Lost'],
];

/**
 * The usage history of a task group from the metrics store of the servers:
 * CPU (average, peak, throttling), memory (average, peak, page cache, swap
 * where the driver measures it, OOM kills) per allocation, the allocations
 * by state with the task restarts, and the right-sizing view (the 95th
 * percentile of the CPU peaks and the memory peak of the range against the
 * allocation). A chart per application value the allocations report (average
 * and peak per allocation) and per value an operator reported for the group.
 *
 *   <Metrics::TaskGroupHistory @namespace="default" @job="api" @group="web"
 *     @reservedCPU={{500}} @reservedMemory={{256}} />
 */
export default class MetricsTaskGroupHistory extends MetricsComponent {
  @tracked range = '1h';
  @tracked history = {};
  @tracked summary = null;
  @tracked apps = [];
  @tracked reported = [];
  @tracked state = 'loading'; // loading, ready, disabled, forbidden, error
  @tracked error = null;

  constructor() {
    super(...arguments);
    this.load.perform();
  }

  @task({ restartable: true })
  *load() {
    const range = this.selectedRange;
    const base = {
      namespace: this.args.namespace,
      job: this.args.job,
      group: this.args.group,
      from: range.from,
      max_points: 240,
    };
    try {
      const names = Object.keys(METRICS);
      // The application values are read while the usage is.
      const [results, apps] = yield Promise.all([
        Promise.all(
          names.map((name) =>
            this.fetch('history', {
              ...base,
              metric: METRICS[name],
            })
          )
        ),
        this.loadApps(base),
      ]);
      if (!results[0].Enabled) {
        this.state = 'disabled';
        return;
      }
      const history = {};
      names.forEach((name, i) => (history[name] = results[i]));
      this.history = history;
      this.apps = apps.apps;
      this.reported = apps.reported;
      this.summary = yield this.fetch('summary', {
        namespace: this.args.namespace,
        job: this.args.job,
        group: this.args.group,
        window: `${range.seconds}s`,
      });
      this.state = 'ready';
    } catch (e) {
      this.state = e instanceof MetricsForbidden ? 'forbidden' : 'error';
      this.error = e.message;
    }
  }

  // The history of every application value of the group and of every value an
  // operator reported for it, read together.
  async loadApps(base) {
    const entry = await this.seriesEntry();
    // A value whose history cannot be read fails on its own, with its error:
    // the usage charts and the other values stay.
    const read = async (kind, names) => {
      const settled = await Promise.allSettled(
        names.map((name) =>
          this.fetch('history', {
            ...base,
            metric: `norca.group.${kind}.${name}`,
          })
        )
      );
      return names.map((name, i) =>
        settled[i].status === 'fulfilled'
          ? { name, history: settled[i].value }
          : { name, error: settled[i].reason?.message || 'unknown error' }
      );
    };
    const [apps, reported] = await Promise.all([
      read('app', [...(entry?.App || [])].sort()),
      read('reported', [...(entry?.Reported || [])].sort()),
    ]);
    return { apps, reported };
  }

  // The entry of the group in the series list, which names the values its
  // allocations and operators report. A list the token may not read, or that
  // fails, leaves the values out: the rest of the card does not depend on it.
  async seriesEntry() {
    try {
      const series = await this.fetch('series');
      const { namespace, job, group } = this.args;
      return (series.Groups || []).find(
        (g) => g.Namespace === namespace && g.JobID === job && g.Group === group
      );
    } catch (e) {
      return undefined;
    }
  }

  get appCharts() {
    return this.valueCharts(this.apps);
  }

  get reportedCharts() {
    return this.valueCharts(this.reported);
  }

  // The application and reported values whose history could not be read.
  get appErrors() {
    return this.apps.filter((a) => a.error);
  }

  get reportedErrors() {
    return this.reported.filter((a) => a.error);
  }

  valueCharts(values) {
    return values
      .filter((a) => (a.history?.Points || []).length)
      .map(({ name, history }) => {
        const avg = points(history);
        const peak = points(history, 'Max');
        const last = avg.length ? avg[avg.length - 1][1] : 0;
        return {
          name,
          summary: `Latest average of ${name}: ${last}. Peak in the range: ${Math.max(
            ...peak.map((p) => p[1])
          )}.`,
          option: this.axisOption(
            [
              {
                name: 'Average',
                type: 'line',
                showSymbol: false,
                lineStyle: { width: 1.5 },
                data: avg,
              },
              {
                name: 'Peak',
                type: 'line',
                showSymbol: false,
                lineStyle: { width: 0 },
                areaStyle: { opacity: 0.2 },
                data: peak,
              },
            ],
            { type: 'value' }
          ),
        };
      });
  }

  // The servers sample the allocations also of task groups whose clients
  // report no usage: either kind of history fills the card.
  get hasUsage() {
    return (this.history.cpu?.Points || []).length > 0;
  }

  get hasAllocations() {
    return ['running', 'starting', 'failed', 'lost', 'restarts'].some(
      (name) => (this.history[name]?.Points || []).length
    );
  }

  get isEmpty() {
    return (
      !this.hasUsage &&
      !this.hasAllocations &&
      !this.appCharts.length &&
      !this.reportedCharts.length &&
      !this.appErrors.length &&
      !this.reportedErrors.length
    );
  }

  // Swap only from the drivers that measure it: no points, no line.
  get hasSwap() {
    return (this.history.swap?.Points || []).length > 0;
  }

  get restartCount() {
    return (this.history.restarts?.Points || []).reduce(
      (sum, p) => sum + p.Avg,
      0
    );
  }

  get allocationsOption() {
    const h = this.history;
    return this.axisOption(
      [
        ...ALLOC_STATES.map(([name, label]) => ({
          name: label,
          type: 'line',
          step: 'end',
          showSymbol: false,
          lineStyle: { width: name === 'running' ? 2 : 1.5 },
          data: points(h[name]),
        })),
        {
          name: 'Restarts',
          type: 'bar',
          yAxisIndex: 1,
          barMaxWidth: 6,
          data: points(h.restarts).filter((p) => p[1] > 0),
        },
      ],
      [
        { type: 'value', min: 0, minInterval: 1 },
        {
          type: 'value',
          min: 0,
          minInterval: 1,
          splitLine: { show: false },
        },
      ]
    );
  }

  get allocationsSummary() {
    const last = (list) => (list.length ? list[list.length - 1][1] : 0);
    const h = this.history;
    return `Latest: ${ALLOC_STATES.map(
      ([name, label]) => `${label.toLowerCase()} ${last(points(h[name]))}`
    ).join(', ')} allocations. ${
      this.restartCount
    } task restarts in the range.`;
  }

  get oomTimes() {
    return (this.history.oom?.Points || [])
      .filter((p) => p.Avg > 0)
      .map((p) => ({ time: Date.parse(p.Time), kills: p.Avg }));
  }

  get oomKills() {
    return this.oomTimes.reduce((sum, p) => sum + p.kills, 0);
  }

  axisOption(series, yAxis) {
    return {
      animation: false,
      legend: { bottom: 0, icon: 'roundRect' },
      tooltip: { trigger: 'axis' },
      grid: { left: 8, right: 8, top: 16, bottom: 32, containLabel: true },
      xAxis: { type: 'time', axisLabel: { hideOverlap: true } },
      yAxis,
      series,
    };
  }

  reservedLine(value, label) {
    if (!(value > 0)) return undefined;
    return {
      symbol: 'none',
      silent: true,
      label: { formatter: label, position: 'insideEndTop' },
      lineStyle: { type: 'dashed' },
      data: [{ yAxis: value }],
    };
  }

  get cpuOption() {
    const h = this.history;
    return this.axisOption(
      [
        {
          name: 'Average',
          type: 'line',
          showSymbol: false,
          lineStyle: { width: 1.5 },
          data: points(h.cpu),
          markLine: this.reservedLine(this.args.reservedCPU, 'Reserved'),
        },
        {
          name: 'Peak',
          type: 'line',
          showSymbol: false,
          lineStyle: { width: 0 },
          areaStyle: { opacity: 0.2 },
          data: points(h.cpu, 'Max'),
        },
        {
          name: 'Throttled',
          type: 'line',
          yAxisIndex: 1,
          showSymbol: false,
          lineStyle: { width: 1, type: 'dotted' },
          data: points(h.throttled),
        },
      ],
      [
        { type: 'value', axisLabel: { formatter: '{value} MHz' } },
        {
          type: 'value',
          min: 0,
          max: 100,
          splitLine: { show: false },
          axisLabel: { formatter: '{value}%' },
        },
      ]
    );
  }

  get memoryOption() {
    const h = this.history;
    const oom = this.oomTimes;
    return this.axisOption(
      [
        {
          name: 'Average',
          type: 'line',
          showSymbol: false,
          lineStyle: { width: 1.5 },
          data: points(h.memory),
          markLine: this.reservedLine(this.args.reservedMemory, 'Reserved'),
        },
        {
          name: 'Peak',
          type: 'line',
          showSymbol: false,
          lineStyle: { width: 0 },
          areaStyle: { opacity: 0.2 },
          data: points(h.memory, 'Max'),
        },
        {
          name: 'Page cache',
          type: 'line',
          showSymbol: false,
          lineStyle: { width: 1, type: 'dotted' },
          data: points(h.cache),
          markLine: oom.length
            ? {
                symbol: 'none',
                silent: true,
                label: { formatter: 'OOM', position: 'end' },
                lineStyle: { type: 'solid', color: '#d63939' },
                data: oom.map((p) => ({ xAxis: p.time })),
              }
            : undefined,
        },
        ...(this.hasSwap
          ? [
              {
                name: 'Swap',
                type: 'line',
                showSymbol: false,
                lineStyle: { width: 1.5, type: 'dashed' },
                data: points(h.swap),
              },
            ]
          : []),
      ],
      { type: 'value', axisLabel: { formatter: '{value} MiB' } }
    );
  }

  get rightSizing() {
    const s = this.summary;
    if (!s || !s.Enabled) return null;
    const cpu = s.Metrics?.[METRICS.cpu];
    const memory = s.Metrics?.[METRICS.memory];
    if (!cpu?.Samples || !memory?.Samples) return null;
    const rows = [];
    const cpuSuggested = recommend(cpu.P95, 50);
    rows.push({
      key: 'cpu',
      label: 'CPU',
      allocated: formatScheduledHertz(s.AllocatedCPUMHz, 'MHz'),
      measured: `${formatScheduledHertz(
        cpu.P95,
        'MHz'
      )} (95th percentile of the peaks)`,
      suggested: formatScheduledHertz(cpuSuggested, 'MHz'),
      change: this.change(s.AllocatedCPUMHz, cpuSuggested),
    });
    const memorySuggested = recommend(memory.Max, 16);
    rows.push({
      key: 'memory',
      label: 'Memory',
      allocated: formatScheduledBytes(s.AllocatedMemoryMB, 'MiB'),
      measured: `${formatScheduledBytes(memory.Max, 'MiB')} (peak)`,
      suggested: formatScheduledBytes(memorySuggested, 'MiB'),
      change: this.change(s.AllocatedMemoryMB, memorySuggested),
    });
    return rows;
  }

  change(allocated, suggested) {
    if (!(allocated > 0) || !(suggested > 0)) return '';
    const percent = Math.round(((suggested - allocated) / allocated) * 100);
    if (Math.abs(percent) < 10) return 'about right';
    return percent < 0 ? `${-percent}% less` : `${percent}% more`;
  }

  get summaryText() {
    const cpu = points(this.history.cpu);
    const memory = points(this.history.memory);
    const last = (list) => (list.length ? list[list.length - 1][1] : 0);
    return `Latest average per allocation: ${formatScheduledHertz(
      last(cpu),
      'MHz'
    )} CPU, ${formatScheduledBytes(last(memory), 'MiB')} memory. ${
      this.oomKills
    } OOM kills in the range.`;
  }
}
