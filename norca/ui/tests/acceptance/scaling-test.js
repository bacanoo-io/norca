/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import { click, currentURL, select, settled, visit } from '@ember/test-helpers';
import { module, test } from 'qunit';
import { setupApplicationTest } from 'ember-qunit';
import { setupMirage } from 'ember-cli-mirage/test-support';
import a11yAudit, { STRICT } from 'nomad-ui/tests/helpers/a11y-audit';
import { seedScaling } from 'nomad-ui/mirage/norca/scaling';
import { collection } from 'nomad-ui/mirage/norca/util';
import { useToken, chartTexts, sendEvents } from 'nomad-ui/tests/helpers/norca';

module('Acceptance | scaling', function (hooks) {
  setupApplicationTest(hooks);
  setupMirage(hooks);

  hooks.beforeEach(function () {
    window.localStorage.clear();
    server.create('agent');
    server.create('node-pool');
    server.create('node');
    useToken(null, 'management');
  });

  test('the policies with engine, bounds, current count and last decision', async function (assert) {
    seedScaling(server);
    await visit('/scaling');

    assert.dom('[data-test-page-title]').hasText('Scaling');
    assert.dom('[data-test-page-pretitle]').hasText('Capacity');
    assert.dom('[data-test-gutter-link="scaling"]').exists();
    assert
      .dom('[data-test-scaling-policies] [data-test-ui-table-row]')
      .exists({ count: 2 });
    const rows = [
      ...document.querySelectorAll(
        '[data-test-scaling-policies] [data-test-ui-table-row]'
      ),
    ];
    const api = rows.find((r) => r.textContent.includes('api'));
    const worker = rows.find((r) => r.textContent.includes('worker'));
    assert
      .dom(api.querySelector('[data-test-policy-engine]'))
      .hasText('built-in');
    assert
      .dom(worker.querySelector('[data-test-policy-engine]'))
      .hasText('external');
    assert.dom(api.querySelector('[data-test-policy-bounds]')).hasText('3–20');
    assert
      .dom(api.querySelector('[data-test-policy-current]'))
      .hasText('6 of 6');
    assert
      .dom(api.querySelector('[data-test-policy-last]'))
      .includesText('4 → 6');
    assert.dom(worker).includesText('disabled');
    assert
      .dom('[data-test-stat="builtin"] [data-test-stat-value]')
      .hasText('1');
    assert
      .dom('[data-test-scaling-timeline] [data-test-timeline-item]')
      .exists({ count: 3 });
    assert.dom('[data-test-scaling-timeline]').includesText('api / web: 4 → 6');
    await a11yAudit(assert, STRICT);
  });

  test('the engine filter shows the policies of one engine', async function (assert) {
    seedScaling(server);
    await visit('/scaling');
    await select('[data-test-engine-filter]', 'external');
    assert
      .dom('[data-test-scaling-policies] [data-test-ui-table-row]')
      .exists({ count: 1 });
    assert.dom('[data-test-scaling-policies]').includesText('worker');
  });

  test('without policies the empty message says how to add one', async function (assert) {
    await visit('/scaling');
    assert
      .dom('[data-test-ui-table-empty]')
      .includesText('Add a scaling block');
    assert.dom('[data-test-scaling-timeline]').includesText('No decisions yet');
  });

  test('the policy details: timing, checks, count chart and decisions', async function (assert) {
    seedScaling(server);
    await visit('/scaling');
    await click('[data-test-policy-link="policy-api-web"]');

    assert.strictEqual(
      currentURL(),
      '/scaling/policy-api-web?namespace=default'
    );
    assert.dom('[data-test-page-title]').hasText('api / web');
    assert
      .dom('[data-test-policy-details]')
      .includesText('built-in (on the leader)');
    assert.dom('[data-test-policy-details]').includesText('30 s');
    assert.dom('[data-test-policy-details]').includesText('2 min');
    assert.dom('[data-test-policy-checks]').includesText('avg_cpu');
    assert
      .dom('[data-test-policy-checks]')
      .includesText('target-value: target=70');
    assert.dom('[data-test-policy-chart] [data-test-chart]').exists();
    const texts = await chartTexts('[data-test-policy-chart]');
    assert.ok(texts.includes('min'), 'the chart marks the minimum count');
    assert.ok(texts.includes('max'), 'the chart marks the maximum count');
    assert
      .dom('[data-test-policy-events] [data-test-ui-table-row]')
      .exists({ count: 3 });
    assert.dom('[data-test-policy-events]').includesText('quota cap');
    assert
      .dom('[data-test-policy-document]')
      .includesText('evaluation_interval');
    await a11yAudit(assert, STRICT);
  });

  test('a policy without on_check_error shows the default of the servers', async function (assert) {
    seedScaling(server);
    const policies = server.db.norcaScalingPolicies;
    const { id } = policies.findBy({ ID: 'policy-api-web' });
    const shown =
      '[data-test-datagrid-item="On check error"] [data-test-datagrid-value]';

    await visit('/scaling/policy-api-web?namespace=default');
    assert.dom(shown).hasText('fail');

    await visit('/scaling');
    policies.update(id, { OnCheckError: undefined });
    await visit('/scaling/policy-api-web?namespace=default');
    assert.dom(shown).hasText('ignore');
  });

  test('a policy without cooldown_on_scale_up shows the default of the servers', async function (assert) {
    seedScaling(server);
    await visit('/scaling/policy-api-web?namespace=default');
    assert
      .dom('[data-test-policy-details]')
      .includesText('2 min, at most the cooldown');

    const policies = server.db.norcaScalingPolicies;
    const { id } = policies.findBy({ ID: 'policy-api-web' });
    policies.update(id, { CooldownOnScaleUp: 45e9 });
    await visit('/scaling');
    await visit('/scaling/policy-api-web?namespace=default');
    assert.dom('[data-test-policy-details]').includesText('45 s');
    assert
      .dom('[data-test-policy-details]')
      .doesNotIncludeText('at most the cooldown');
  });

  test('the policy page draws the store series its checks read', async function (assert) {
    seedScaling(server);
    const policy = server.db.norcaScalingPolicies.findBy({
      ID: 'policy-api-web',
    });
    server.db.norcaScalingPolicies.update(policy.id, {
      Checks: [
        { ...policy.Checks[0], Name: 'inflight', Query: 'app.inflight' },
        // a query of the plugin-based scaling names no series of the store
        { ...policy.Checks[0], Name: 'plugin', Query: 'avg_cpu' },
      ],
    });
    await visit('/scaling/policy-api-web?namespace=default');

    assert.dom('[data-test-scaling-history]').exists();
    const urls = server.pretender.handledRequests
      .map((r) => r.url)
      .filter((url) => url.includes('/v1/metrics/history'));
    assert.ok(
      urls.some((url) => url.includes('metric=norca.group.app.inflight')),
      'the series of the check is read'
    );
    assert.notOk(
      urls.some((url) => url.includes('avg_cpu')),
      'the plugin query is not read from the store'
    );
  });

  test('the policy page draws the series of a check on a reported value', async function (assert) {
    seedScaling(server);
    const policy = server.db.norcaScalingPolicies.findBy({
      ID: 'policy-api-web',
    });
    server.db.norcaScalingPolicies.update(policy.id, {
      Checks: [
        { ...policy.Checks[0], Name: 'queue', Query: 'reported.queue_depth' },
      ],
    });
    await visit('/scaling/policy-api-web?namespace=default');

    assert.dom('[data-test-scaling-history]').exists();
    const urls = server.pretender.handledRequests
      .map((r) => r.url)
      .filter((url) => url.includes('/v1/metrics/history'));
    assert.ok(
      urls.some((url) =>
        url.includes('metric=norca.group.reported.queue_depth')
      ),
      'the series of the check is read'
    );
  });

  // The policy of a custom object: reported.x is the value reported for the
  // object, which the decision reads; group.reported.x is that of the group.
  function scaleObject(namespaced) {
    seedScaling(server);
    collection(server.db, 'norcaObjectKinds').insert({
      Group: 'db.example.com',
      Kind: 'PostgresCluster',
      Namespaced: namespaced,
    });
    const policy = server.db.norcaScalingPolicies.findBy({
      ID: 'policy-api-web',
    });
    server.db.norcaScalingPolicies.update(policy.id, {
      Policy: {
        ...policy.Policy,
        target: [
          {
            'custom-object': [
              { kind: 'db.example.com/PostgresCluster', name: 'billing' },
            ],
          },
        ],
      },
      Checks: [
        { ...policy.Checks[0], Name: 'lag', Query: 'reported.lag' },
        { ...policy.Checks[0], Name: 'queue', Query: 'group.reported.queue' },
      ],
    });
  }

  function historyUrls() {
    return server.pretender.handledRequests
      .map((r) => decodeURIComponent(r.url))
      .filter((url) => url.includes('/v1/metrics/history'));
  }

  test('the policy page of a custom object draws the values reported for the object', async function (assert) {
    scaleObject(true);
    await visit('/scaling/policy-api-web?namespace=default');

    assert.dom('[data-test-scaling-history]').exists();
    const urls = historyUrls();
    const objectReads = urls.filter((url) =>
      url.includes('metric=norca.object.reported.lag')
    );
    assert.ok(objectReads.length, 'the series of the object is read');
    assert.ok(
      objectReads.every(
        (url) =>
          url.includes('ns=default') &&
          url.includes('kind=db.example.com/PostgresCluster') &&
          url.includes('name=billing')
      ),
      'with the labels of the object'
    );
    assert.notOk(
      urls.some((url) => url.includes('metric=norca.group.reported.lag')),
      'reported.lag is not the series of the group'
    );
    assert.ok(
      urls.some((url) => url.includes('metric=norca.group.reported.queue')),
      'group.reported.queue is the series of the group'
    );
  });

  test('the object of a cluster-scoped kind is read without a namespace', async function (assert) {
    scaleObject(false);
    await visit('/scaling/policy-api-web?namespace=default');

    const objectReads = historyUrls().filter((url) =>
      url.includes('metric=norca.object.reported.lag')
    );
    assert.ok(objectReads.length, 'the series of the object is read');
    assert.ok(
      objectReads.every(
        (url) => !/[?&]ns=/.test(url) && url.includes('name=billing')
      ),
      'without the ns label'
    );
  });

  test('the policy page of a custom object shows the scaling overview of the object', async function (assert) {
    scaleObject(true);
    const labels = {
      ns: 'default',
      job: 'api',
      group: 'web',
      policy: 'policy-api-web',
      kind: 'db.example.com/PostgresCluster',
      name: 'billing',
    };
    server.metricsGauges = [
      { Metric: 'norca.scaling.desired', Labels: labels },
      { Metric: 'norca.scaling.running', Labels: labels },
    ];
    await visit('/scaling/policy-api-web?namespace=default');

    assert.dom('[data-test-scaling-overview]').exists();
    assert.dom('[data-test-scaling-overview-error]').doesNotExist();
    assert.ok(
      historyUrls().some(
        (url) =>
          url.includes('metric=norca.scaling.desired') &&
          url.includes('kind=db.example.com/PostgresCluster') &&
          url.includes('name=billing')
      ),
      'the scaling series of the object are read'
    );
  });

  // The job of the seeded policy, with its task groups.
  function createScaledJob(groups = ['web']) {
    server.create('namespace', { id: 'default' });
    const job = server.create('job', {
      id: 'api',
      name: 'api',
      groupCount: 0,
      createAllocations: false,
      shallow: true,
      noActiveDeployment: true,
      namespaceId: 'default',
    });
    const taskGroupIds = groups.map(
      (name) =>
        server.create('task-group', {
          job,
          name,
          count: 3,
          shallow: true,
          withScaling: true,
        }).id
    );
    job.update({ taskGroupIds });
  }

  test('the job shows the decisions for its own groups only', async function (assert) {
    seedScaling(server);
    createScaledJob(['web', 'api']);
    await visit('/jobs/api@default/scaling');
    assert.dom('[data-test-scaling-decision]').doesNotExist();

    // The keys as the servers set them: the job, then the group and the
    // policy. Both jobs have a group with the name of the first one.
    const decision = (jobID, group, reason) => ({
      Topic: 'Scaling',
      Type: 'ScalingDecision',
      Key: jobID,
      FilterKeys: [group, `policy-${jobID}-${group}`],
      Namespace: 'default',
      Index: 100,
      Payload: {
        JobID: jobID,
        Namespace: 'default',
        Group: group,
        PreviousCount: 3,
        Count: 4,
        Reason: reason,
      },
    });
    sendEvents(this.owner, 'default', [
      decision('api', 'web', 'more requests'),
    ]);
    sendEvents(this.owner, 'default', [decision('other', 'api', 'not ours')]);
    await settled();
    assert.dom('[data-test-scaling-decision]').exists({ count: 1 });
    assert.dom('[data-test-scaling-decision]').includesText('more requests');
  });

  test('the events of a job have its allocations, evaluations and deployments', async function (assert) {
    createScaledJob();
    await visit('/jobs/api@default/events');
    assert.dom('[data-test-job-events-empty]').exists();

    // Their own key is their ID; the job is one of the filter keys.
    const event = (Topic, jobID) => ({
      Topic,
      Type: `${Topic}Updated`,
      Key: `${Topic}-${jobID}`,
      FilterKeys: [jobID],
      Namespace: 'default',
      Index: 100,
      Payload: {
        [Topic]: {
          ID: `${Topic}-${jobID}`,
          JobID: jobID,
          Namespace: 'default',
        },
      },
    });
    const topics = ['Allocation', 'Evaluation', 'Deployment'];
    sendEvents(
      this.owner,
      'default',
      topics.flatMap((topic) => [event(topic, 'api'), event(topic, 'other')])
    );
    await settled();
    assert
      .dom('[data-test-job-events] [data-test-timeline-item]')
      .exists({ count: 3 });
  });

  test('the policy is edited in the scaling block editor of its job', async function (assert) {
    seedScaling(server);
    createScaledJob();

    await visit('/scaling/policy-api-web?namespace=default');
    await click('[data-test-edit-scaling-policy]');
    assert.dom('[data-test-scaling-policy-editor]').exists();
    assert.dom('[data-test-unified-editor]').exists();
    await a11yAudit(assert, STRICT);
  });

  test('a token without submit-job cannot edit a policy', async function (assert) {
    seedScaling(server);
    useToken({
      Namespaces: [
        { Name: 'default', Capabilities: ['list-jobs', 'read-job'] },
      ],
    });
    await visit('/scaling/policy-api-web?namespace=default');
    assert.dom('[data-test-page-title]').hasText('api / web');
    assert.dom('[data-test-edit-scaling-policy]').doesNotExist();
  });

  test('an unknown policy says what to do', async function (assert) {
    await visit('/scaling/nope?namespace=default');
    assert
      .dom('[data-test-policy-error]')
      .includesText('removed with the scaling block');
  });
});
