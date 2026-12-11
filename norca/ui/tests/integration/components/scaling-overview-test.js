/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { setupRenderingTest } from 'ember-qunit';
import { render, waitFor } from '@ember/test-helpers';
import hbs from 'htmlbars-inline-precompile';
import startMirage from 'ember-cli-mirage/start-mirage';
import { Response } from 'miragejs';
import { componentA11yAudit } from 'nomad-ui/tests/helpers/a11y-audit';

const scalingGauge = (metric, extra = {}) => ({
  Metric: metric,
  Labels: {
    ns: 'default',
    job: 'api',
    group: 'web',
    policy: 'policy-api-web',
    kind: '',
    name: '',
    ...extra,
  },
});

module('Integration | Component | Metrics scaling overview', function (hooks) {
  setupRenderingTest(hooks);

  hooks.beforeEach(function () {
    this.server = startMirage(this.owner);
    this.server.metricsGroups = [
      {
        Namespace: 'default',
        JobID: 'api',
        Group: 'web',
        App: ['inflight'],
        Scaled: true,
      },
    ];
    this.server.metricsGauges = [
      scalingGauge('norca.scaling.desired'),
      scalingGauge('norca.scaling.running'),
      scalingGauge('norca.scaling.observed'),
      scalingGauge('norca.scaling.held', { reason: 'cooldown' }),
    ];
  });

  hooks.afterEach(function () {
    this.server.shutdown();
  });

  const overview = hbs`
    <Metrics::ScalingOverview @namespace="default" @job="api" @group="web" />
  `;

  const requests = (server) =>
    server.pretender.handledRequests
      .map((r) => r.url)
      .filter((url) => url.includes('/v1/metrics/history'));

  test('Must pass an accessibility audit', async function (assert) {
    assert.expect(1);
    await render(overview);
    await waitFor('[data-test-scaling-overview-chart]');
    await componentA11yAudit(this.element, assert);
  });

  test('one chart has the desired and running counts, the load and the held bands', async function (assert) {
    assert.expect(11);
    await render(overview);
    await waitFor('[data-test-scaling-overview-chart]');

    assert.dom('[data-test-scaling-overview]').exists();
    assert
      .dom('[data-test-scaling-overview] [data-test-chart-summary]')
      .includesText('Desired')
      .includesText('Running')
      .includesText('CPU');
    assert.dom('[data-test-held-band="cooldown"]').exists({ count: 1 });
    assert
      .dom('[data-test-held-band="cooldown"]')
      .includesText('held: cooldown');

    const urls = requests(this.server);
    for (const metric of [
      'norca.scaling.desired',
      'norca.scaling.running',
      'norca.group.cpu',
    ]) {
      assert.ok(
        urls.some((url) => url.includes(`metric=${metric}`)),
        `${metric} is read`
      );
    }
    assert.ok(
      urls.some(
        (url) =>
          url.includes('metric=norca.scaling.desired') &&
          url.includes('ns=default') &&
          url.includes('job=api') &&
          url.includes('group=web') &&
          url.includes('policy=policy-api-web')
      ),
      'the scaling series are read with the labels of the policy'
    );
    assert.ok(
      urls.some(
        (url) =>
          url.includes('metric=norca.scaling.held') &&
          url.includes('reason=cooldown')
      ),
      'the hold is read for its reason'
    );
  });

  test('the load is the series of the first check', async function (assert) {
    await render(
      hbs`<Metrics::ScalingOverview @namespace="default" @job="api" @group="web" @checkMetrics={{array "norca.group.app.inflight"}} />`
    );
    await waitFor('[data-test-scaling-overview-chart]');

    assert
      .dom('[data-test-scaling-overview] [data-test-chart-summary]')
      .includesText('inflight');
    const urls = requests(this.server);
    assert.ok(
      urls.some((url) => url.includes('metric=norca.group.app.inflight'))
    );
    assert.notOk(urls.some((url) => url.includes('metric=norca.group.cpu')));
  });

  test('a group that is not scaled has no overview', async function (assert) {
    this.server.metricsGroups = [
      {
        Namespace: 'default',
        JobID: 'api',
        Group: 'web',
        Scaled: false,
      },
    ];
    await render(overview);

    assert.dom('[data-test-scaling-overview]').doesNotExist();
  });

  test('a failing series list leaves the overview out of a group page', async function (assert) {
    this.server.get('/metrics/series', () => new Response(500, {}, 'boom'));
    await render(overview);

    assert.dom('[data-test-scaling-overview]').doesNotExist();
    assert.dom('[data-test-scaling-overview-error]').doesNotExist();
  });

  test('a failing history of a scaled group shows the error', async function (assert) {
    this.server.get('/metrics/history', () => new Response(500, {}, 'boom'));
    await render(overview);
    await waitFor('[data-test-scaling-overview-error]');

    assert.dom('[data-test-scaling-overview-error]').includesText('boom');
  });

  test('a failing series list on a policy page shows the error', async function (assert) {
    this.server.get('/metrics/series', () => new Response(500, {}, 'boom'));
    await render(
      hbs`<Metrics::ScalingOverview @namespace="default" @job="api" @group="web" @policy="policy-api-web" />`
    );
    await waitFor('[data-test-scaling-overview-error]');

    assert.dom('[data-test-scaling-overview-error]').exists();
  });

  test('without a hold there is no band', async function (assert) {
    this.server.metricsGauges = this.server.metricsGauges.filter(
      (g) => g.Metric !== 'norca.scaling.held'
    );
    await render(overview);
    await waitFor('[data-test-scaling-overview-chart]');

    assert.dom('[data-test-held-band]').doesNotExist();
  });

  test('a group page reads the series of the current policy of the group', async function (assert) {
    // A purged and registered again job keeps the series of its old policy
    // for the retention; it comes first in the list here.
    this.server.metricsGauges = [
      scalingGauge('norca.scaling.desired', { policy: 'policy-old' }),
      scalingGauge('norca.scaling.held', {
        policy: 'policy-old',
        reason: 'gate',
      }),
      ...this.server.metricsGauges,
    ];
    await render(
      hbs`<Metrics::ScalingOverview @namespace="default" @job="api" @group="web" @currentPolicy="policy-api-web" />`
    );
    await waitFor('[data-test-scaling-overview-chart]');

    const urls = requests(this.server).filter((url) =>
      url.includes('metric=norca.scaling.')
    );
    assert.ok(
      urls.some(
        (url) =>
          url.includes('metric=norca.scaling.desired') &&
          url.includes('policy=policy-api-web')
      ),
      'the series of the current policy are read'
    );
    assert.notOk(
      urls.some((url) => url.includes('policy=policy-old')),
      'the series of the old policy are not'
    );
  });

  test('a group page without a series of the current policy has no overview', async function (assert) {
    await render(
      hbs`<Metrics::ScalingOverview @namespace="default" @job="api" @group="web" @currentPolicy="policy-new" />`
    );

    assert.dom('[data-test-scaling-overview]').doesNotExist();
    assert.dom('[data-test-scaling-overview-error]').doesNotExist();
  });

  test('the policy page of a custom object shows the series of the object', async function (assert) {
    assert.expect(5);
    const object = {
      kind: 'db.example.com/PostgresCluster',
      name: 'billing',
    };
    this.server.metricsGauges = [
      scalingGauge('norca.scaling.desired', object),
      scalingGauge('norca.scaling.running', object),
      scalingGauge('norca.scaling.held', { ...object, reason: 'cooldown' }),
    ];
    this.object = { ns: 'default', ...object };
    await render(
      hbs`<Metrics::ScalingOverview @namespace="default" @job="api" @group="web" @policy="policy-api-web" @checkMetrics={{array "norca.object.reported.lag"}} @object={{this.object}} />`
    );
    await waitFor('[data-test-scaling-overview-chart]');

    assert.dom('[data-test-scaling-overview-error]').doesNotExist();
    assert.dom('[data-test-held-band="cooldown"]').exists({ count: 1 });
    const urls = requests(this.server).map((url) => decodeURIComponent(url));
    for (const metric of ['norca.scaling.desired', 'norca.scaling.running']) {
      assert.ok(
        urls.some(
          (url) =>
            url.includes(`metric=${metric}`) &&
            url.includes('policy=policy-api-web') &&
            url.includes('kind=db.example.com/PostgresCluster') &&
            url.includes('name=billing')
        ),
        `${metric} is read with the labels of the object`
      );
    }
    assert.ok(
      urls.some(
        (url) =>
          url.includes('metric=norca.object.reported.lag') &&
          url.includes('name=billing')
      ),
      'the load is the value reported for the object'
    );
  });

  test('the policy page of a custom object without its series has no overview', async function (assert) {
    // The series of the task group are not those of the object.
    this.object = {
      ns: 'default',
      kind: 'db.example.com/PostgresCluster',
      name: 'billing',
    };
    await render(
      hbs`<Metrics::ScalingOverview @namespace="default" @job="api" @group="web" @policy="policy-api-web" @object={{this.object}} />`
    );

    assert.dom('[data-test-scaling-overview]').doesNotExist();
  });
});
