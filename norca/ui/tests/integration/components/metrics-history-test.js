/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { setupRenderingTest } from 'ember-qunit';
import { click, render, waitFor } from '@ember/test-helpers';
import hbs from 'htmlbars-inline-precompile';
import startMirage from 'ember-cli-mirage/start-mirage';
import { Response } from 'miragejs';
import {
  recommend,
  points,
  rangesFor,
  clampRange,
} from 'nomad-ui/utils/metrics-history';
import { componentA11yAudit } from 'nomad-ui/tests/helpers/a11y-audit';

module('Integration | Component | Metrics history', function (hooks) {
  setupRenderingTest(hooks);

  hooks.beforeEach(function () {
    this.server = startMirage(this.owner);
  });

  hooks.afterEach(function () {
    this.server.shutdown();
  });

  const taskGroup = hbs`
    <Metrics::TaskGroupHistory @namespace="default" @job="api" @group="web"
      @reservedCPU={{500}} @reservedMemory={{256}} />
  `;

  const requests = (server, path) =>
    server.pretender.handledRequests
      .map((r) => r.url)
      .filter((url) => url.includes(path));

  test('Must pass an accessibility audit', async function (assert) {
    assert.expect(1);
    await render(taskGroup);
    await waitFor('[data-test-usage-cpu]');
    await componentA11yAudit(this.element, assert);
  });

  test('the task group history shows CPU, memory, OOM kills and right-sizing', async function (assert) {
    await render(taskGroup);
    await waitFor('[data-test-usage-cpu]');

    assert.dom('[data-test-usage-cpu]').exists();
    assert.dom('[data-test-usage-memory]').exists();
    assert.dom('[data-test-usage-oom]').hasText('1 OOM kills');
    assert
      .dom('[data-test-usage-suggested="cpu"]')
      .includesText('400 MHz', 'the CPU peak with 20% headroom')
      .includesText('20% less');
    assert
      .dom('[data-test-usage-suggested="memory"]')
      .includesText('256 MiB')
      .includesText('about right');

    const history = requests(this.server, '/v1/metrics/history');
    assert.ok(
      history.some(
        (url) =>
          url.includes('metric=norca.group.cpu_mhz') &&
          url.includes('job=api') &&
          url.includes('group=web') &&
          url.includes('from=1h')
      ),
      'the CPU history of the group is read for the last hour'
    );

    await click('[data-test-tab="7d"]');

    assert.ok(
      requests(this.server, '/v1/metrics/history').some((url) =>
        url.includes('from=168h')
      ),
      'a range of 7 days is read after selecting it'
    );
    assert.ok(
      requests(this.server, '/v1/metrics/summary').some((url) =>
        url.includes('window=604800s')
      ),
      'the right-sizing covers the range'
    );
  });

  test('the task group history shows the allocations by state and the restarts', async function (assert) {
    assert.expect(7);
    await render(taskGroup);
    await waitFor('[data-test-usage-allocations]');

    assert.dom('[data-test-usage-restarts]').hasText('2 restarts');
    assert
      .dom('[data-test-usage-allocations] [data-test-chart-summary]')
      .includesText('running 3')
      .includesText('failed 1');
    for (const metric of [
      'allocs_starting',
      'allocs_failed',
      'allocs_lost',
      'restarts',
    ]) {
      assert.ok(
        requests(this.server, '/v1/metrics/history').some((url) =>
          url.includes(`metric=norca.group.${metric}`)
        ),
        `${metric} is read`
      );
    }
  });

  test('the swap is drawn only when it has points', async function (assert) {
    await render(taskGroup);
    await waitFor('[data-test-usage-memory]');
    assert
      .dom('[data-test-usage-memory]')
      .doesNotHaveAttribute('data-test-usage-swap', 'no swap points: no line');

    this.server.metricsWithoutPoints = [];
    await click('[data-test-tab="24h"]');
    assert.dom('[data-test-usage-memory]').hasAttribute('data-test-usage-swap');
  });

  test('allocations without usage still fill the card', async function (assert) {
    this.server.metricsWithoutPoints = [
      'norca.group.cpu_mhz',
      'norca.group.memory_mb',
      'norca.group.memory_swap_mb',
    ];
    await render(taskGroup);
    await waitFor('[data-test-usage-allocations]');
    assert.dom('[data-test-usage-no-usage]').exists();
    assert.dom('[data-test-usage-cpu]').doesNotExist();
    assert.dom('[data-test-usage-empty]').doesNotExist();
  });

  test('the ranges are limited to the retention of the store', async function (assert) {
    this.server.metricsRetention = 7 * 86400e9;
    await render(taskGroup);
    await waitFor('[data-test-usage-cpu]');

    assert.dom('[data-test-tab="1h"]').exists();
    assert.dom('[data-test-tab="24h"]').exists();
    assert.dom('[data-test-tab="7d"]').exists('7 days fit a retention of 7d');
    assert
      .dom('[data-test-tab="30d"]')
      .doesNotExist('30 days are not offered with a retention of 7d');
  });

  test('a selected range longer than the retention falls back to the longest held', async function (assert) {
    this.server.metricsRetention = 2 * 3600e9;
    await render(
      hbs`<Metrics::ScalingHistory @namespace="default" @job="api" @group="web" />`
    );
    await waitFor('[data-test-scaling-history-chart]');

    assert.dom('[data-test-tab]').exists({ count: 1 });
    assert.dom('[data-test-tab="1h"]').hasAttribute('aria-selected', 'true');
  });

  test('without a retention in the answer all ranges are offered', async function (assert) {
    this.server.metricsRetention = 0;
    await render(taskGroup);
    await waitFor('[data-test-usage-cpu]');
    assert.dom('[data-test-tab="30d"]').exists();
  });

  test('the ranges helpers', function (assert) {
    assert.deepEqual(
      rangesFor(7 * 86400e9).map((r) => r.id),
      ['1h', '24h', '7d']
    );
    assert.deepEqual(
      rangesFor(720 * 3600e9).map((r) => r.id),
      ['1h', '24h', '7d', '30d']
    );
    assert.deepEqual(
      rangesFor(3600e9).map((r) => r.id),
      ['1h']
    );
    assert.strictEqual(rangesFor(null).length, 4);
    assert.strictEqual(clampRange('30d', rangesFor(86400e9)).id, '24h');
  });

  test('the task group history explains a disabled store', async function (assert) {
    this.server.metricsStoreEnabled = false;
    await render(taskGroup);
    await waitFor('[data-test-usage-disabled]');
    assert
      .dom('[data-test-usage-disabled]')
      .includesText('metrics_store.enabled = false');
  });

  test('the task group history explains a denied token', async function (assert) {
    this.server.get(
      '/metrics/history',
      () => new Response(403, {}, 'Permission denied')
    );
    await render(taskGroup);
    await waitFor('[data-test-usage-forbidden]');
    assert.dom('[data-test-usage-forbidden]').exists();
    assert.dom('[data-test-usage-cpu]').doesNotExist();
  });

  test('the scaling history shows usage against running allocations', async function (assert) {
    await render(
      hbs`<Metrics::ScalingHistory @namespace="default" @job="api" @group="web" />`
    );
    await waitFor('[data-test-scaling-history-chart]');
    assert.dom('[data-test-scaling-history-chart]').exists();
    assert.ok(
      requests(this.server, '/v1/metrics/history').some((url) =>
        url.includes('metric=norca.group.allocs_running')
      )
    );
  });

  test('the task group history draws a chart per application value', async function (assert) {
    this.server.metricsGroups = [
      {
        Namespace: 'default',
        JobID: 'api',
        Group: 'web',
        App: ['inflight', 'queue.depth'],
        Scaled: false,
      },
      // another group's values are not drawn
      {
        Namespace: 'default',
        JobID: 'api',
        Group: 'worker',
        App: ['jobs'],
        Scaled: false,
      },
    ];
    await render(taskGroup);
    await waitFor('[data-test-app-metric="inflight"]');

    assert.dom('[data-test-app-metric="inflight"]').exists({ count: 1 });
    assert.dom('[data-test-app-metric="queue.depth"]').exists({ count: 1 });
    assert.dom('[data-test-app-metric="jobs"]').doesNotExist();
    const urls = requests(this.server, '/v1/metrics/history');
    assert.ok(
      urls.some(
        (url) =>
          url.includes('metric=norca.group.app.inflight') &&
          url.includes('job=api') &&
          url.includes('group=web')
      ),
      'the history of the value is read'
    );
  });

  test('the task group history draws a chart per reported value', async function (assert) {
    this.server.metricsGroups = [
      {
        Namespace: 'default',
        JobID: 'api',
        Group: 'web',
        App: ['inflight'],
        Reported: ['queue_depth', 'backlog'],
        Scaled: false,
      },
      // another group's values are not drawn
      {
        Namespace: 'default',
        JobID: 'api',
        Group: 'worker',
        Reported: ['jobs'],
        Scaled: false,
      },
    ];
    await render(taskGroup);
    await waitFor('[data-test-reported-metric="queue_depth"]');

    assert
      .dom('[data-test-reported-metric="queue_depth"]')
      .exists({ count: 1 });
    assert.dom('[data-test-reported-metric="backlog"]').exists({ count: 1 });
    assert.dom('[data-test-reported-metric="jobs"]').doesNotExist();
    assert
      .dom('[data-test-app-metric="inflight"]')
      .exists({ count: 1 }, 'the application values are still drawn');
    const urls = requests(this.server, '/v1/metrics/history');
    assert.ok(
      urls.some(
        (url) =>
          url.includes('metric=norca.group.reported.queue_depth') &&
          url.includes('job=api') &&
          url.includes('group=web')
      ),
      'the history of the value is read'
    );
  });

  const valueGroup = {
    Namespace: 'default',
    JobID: 'api',
    Group: 'web',
    App: ['inflight'],
    Reported: ['queue_depth', 'backlog'],
    Scaled: false,
  };

  test('a reported value whose history fails says so and leaves the other charts drawn', async function (assert) {
    this.server.metricsGroups = [valueGroup];
    this.server.metricsFailing = ['norca.group.reported.queue_depth'];
    await render(taskGroup);
    await waitFor('[data-test-reported-metric="backlog"]');

    assert.dom('[data-test-usage-error]').doesNotExist();
    assert.dom('[data-test-usage-cpu]').exists('the usage charts stay');
    assert.dom('[data-test-app-metric="inflight"]').exists({ count: 1 });
    assert.dom('[data-test-reported-metric="backlog"]').exists({ count: 1 });
    assert.dom('[data-test-reported-metric="queue_depth"]').doesNotExist();
    assert
      .dom('[data-test-reported-metric-error="queue_depth"]')
      .exists({ count: 1 }, 'the failed value is named')
      .includesText('queue_depth')
      .includesText('The history could not be read');
    assert.dom('[data-test-reported-metric-error="backlog"]').doesNotExist();
  });

  test('an application value whose history fails says so and leaves the other charts drawn', async function (assert) {
    this.server.metricsGroups = [valueGroup];
    this.server.metricsFailing = ['norca.group.app.inflight'];
    await render(taskGroup);
    await waitFor('[data-test-reported-metric="queue_depth"]');

    assert.dom('[data-test-usage-error]').doesNotExist();
    assert.dom('[data-test-usage-cpu]').exists('the usage charts stay');
    assert.dom('[data-test-app-metric="inflight"]').doesNotExist();
    assert
      .dom('[data-test-app-metric-error="inflight"]')
      .exists({ count: 1 }, 'the failed value is named')
      .includesText('inflight');
    assert.dom('[data-test-reported-metric="queue_depth"]').exists();
    assert.dom('[data-test-reported-metric="backlog"]').exists();
  });

  test('a group whose only value fails shows the failure, not an empty history', async function (assert) {
    this.server.metricsGroups = [
      { ...valueGroup, App: [], Reported: ['queue_depth'] },
    ];
    this.server.metricsFailing = ['norca.group.reported.queue_depth'];
    this.server.metricsWithoutPoints = [
      'cpu_mhz',
      'cpu_throttled',
      'memory_mb',
      'memory_cache_mb',
      'memory_swap_mb',
      'oom_kills',
      'restarts',
      'allocs_running',
      'allocs_starting',
      'allocs_failed',
      'allocs_lost',
    ].map((name) => `norca.group.${name}`);
    await render(taskGroup);
    await waitFor('[data-test-reported-metric-error="queue_depth"]');

    assert.dom('[data-test-usage-empty]').doesNotExist();
  });

  test('a group without reported values has no such chart', async function (assert) {
    await render(taskGroup);
    await waitFor('[data-test-usage-cpu]');
    assert.dom('[data-test-reported-metric]').doesNotExist();
  });

  test('a group without application values has no such chart', async function (assert) {
    await render(taskGroup);
    await waitFor('[data-test-usage-cpu]');
    assert.dom('[data-test-app-metric]').doesNotExist();
  });

  test('the scaling history draws the store series of the checks', async function (assert) {
    await render(
      hbs`<Metrics::ScalingHistory @namespace="default" @job="api" @group="web" @checkMetrics={{array "norca.group.app.inflight" "norca.group.cpu"}} />`
    );
    await waitFor('[data-test-scaling-history-chart]');

    const urls = requests(this.server, '/v1/metrics/history');
    assert.ok(
      urls.some((url) => url.includes('metric=norca.group.app.inflight')),
      'the series of a check is read'
    );
    assert
      .dom('[data-test-scaling-history-chart] [data-test-chart-summary]')
      .includesText('inflight');
    assert.strictEqual(
      urls.filter((url) => url.includes('metric=norca.group.cpu')).length,
      1,
      'the CPU series of the chart is not read twice'
    );
  });

  test('the cluster capacity offers the datacenters and node pools', async function (assert) {
    await render(hbs`<Metrics::ClusterHistory />`);
    await waitFor('[data-test-cluster-history-chart]');
    assert.dom('[data-test-cluster-history-scope]').exists();
    assert.ok(
      requests(this.server, '/v1/metrics/history').some(
        (url) =>
          url.includes('metric=norca.cluster.cpu_allocated') &&
          url.includes('dc=dc1') &&
          url.includes('pool=default')
      )
    );
  });

  test('the cluster capacity is left out without node read access', async function (assert) {
    this.server.get(
      '/metrics/series',
      () => new Response(403, {}, 'Permission denied')
    );
    await render(hbs`<Metrics::ClusterHistory />`);

    assert.dom('[data-test-cluster-history]').doesNotExist();
  });

  test('the helpers', function (assert) {
    assert.strictEqual(recommend(300, 50), 400);
    assert.strictEqual(recommend(0, 50), 0);
    assert.deepEqual(
      points({
        Points: [{ Time: '2026-10-31T10:00:00Z', Avg: 1.234, Max: 2 }],
      }),
      [[Date.parse('2026-10-31T10:00:00Z'), 1.23]]
    );
  });
});
