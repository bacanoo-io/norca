/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { setupRenderingTest } from 'ember-qunit';
import { click, find, findAll, render } from '@ember/test-helpers';
import hbs from 'htmlbars-inline-precompile';
import startMirage from 'ember-cli-mirage/start-mirage';
import { Response } from 'miragejs';
import { componentA11yAudit } from 'nomad-ui/tests/helpers/a11y-audit';

const minute = 60e9;

const config = (overrides = {}) => ({
  Enabled: true,
  DryRun: false,
  Interval: 5 * minute,
  MaxConcurrentDrains: 2,
  DrainTimeout: 30 * minute,
  FragmentationThreshold: 0.3,
  Scope: 'datacenter',
  ...overrides,
});

const activeStatus = () => ({
  Server: 'server-1.global',
  Mode: 'active',
  Running: true,
  Config: config(),
  LastPass: {
    Time: new Date(Date.now() - 2 * minute).toISOString(),
    Duration: 250e6,
    Error: '',
    Scope: 'datacenter',
    Fragmentation: [
      {
        NodePool: 'default',
        Datacenter: 'dc1',
        CPU: 0.41,
        Memory: 0.2,
        Max: 0.41,
      },
      {
        NodePool: 'batch',
        Datacenter: 'dc2',
        CPU: 0.1,
        Memory: 0.12,
        Max: 0.12,
      },
    ],
    Plans: [
      {
        NodeID: 'n-plan',
        NodeName: 'plan-node',
        NodePool: 'default',
        Datacenter: 'dc1',
        Scope: 'datacenter',
        Before: { CPU: 0.41, Memory: 0.2, Max: 0.41 },
        After: { CPU: 0.2, Memory: 0.2, Max: 0.2 },
        Improvement: 0.21,
        Utilization: 0.18,
        Moves: [{ AllocID: 'a-1', TargetNodeID: 'n-2', HintDatacenter: '' }],
      },
    ],
    Skips: Array.from({ length: 12 }, (_, i) => ({
      NodePool: 'default',
      Datacenter: 'dc1',
      NodeID: `skip-${i}`,
      NodeName: `skip-node-${i}`,
      Kind: 'utilization',
      Reason: `utilization 0.${50 + i} above 0.4`,
    })),
    SkipsDropped: 3,
    Drains: [
      {
        NodeID: 'drain-node-id',
        NodeName: 'draining-node',
        StartedAt: new Date(Date.now() - 5 * minute).toISOString(),
        RequestedBy: 'acc-7',
        Meta: { 'norca.rebalance.reason': 'fragmentation above threshold' },
      },
    ],
    Cooldowns: [
      {
        NodeID: 'cool-1',
        NodeName: 'cooling-node',
        Until: new Date(Date.now() + 30 * minute).toISOString(),
        DrainBy: 'rebalancer',
        BackedOff: true,
        CancelReason: 'node protected: norca.rebalance.protect = "true"',
      },
    ],
  },
});

module('Integration | Component | Rebalancer status card', function (hooks) {
  setupRenderingTest(hooks);

  hooks.beforeEach(function () {
    this.server = startMirage(this.owner);
    this.owner.setupRouter();
  });

  hooks.afterEach(function () {
    this.server.shutdown();
  });

  const serve = (ctx, status) =>
    ctx.server.get('/operator/rebalancer', () => status);

  test('renders an active status', async function (assert) {
    serve(this, activeStatus());
    await render(hbs`<Rebalancer::StatusCard />`);

    assert.dom('[data-test-rebalancer-card]').exists();
    assert.dom('[data-test-card-title]').hasText('Rebalancer');
    assert
      .dom('[data-test-rebalancer-card]')
      .includesText(
        'From the leader of this region: what the last pass measured and decided'
      );
    assert.dom('[data-test-rebalancer-mode]').hasText('Active');
    assert.dom('[data-test-rebalancer-server]').hasText('server-1.global');
    assert.dom('[data-test-rebalancer-scope]').hasText('datacenter');
    assert.dom('[data-test-rebalancer-interval]').hasText('5m');
    assert.dom('[data-test-rebalancer-threshold]').hasText('0.30');
    assert.dom('[data-test-rebalancer-max-drains]').hasText('2');
    assert
      .dom('[data-test-rebalancer-last-pass]')
      .hasText(/ago, took 250 ms$/, 'the age, then how long the pass took');

    assert.dom('[data-test-rebalancer-frag-row]').exists({ count: 2 });
    assert.dom('[data-test-rebalancer-frag-high]').exists({ count: 1 });
    assert.dom('[data-test-rebalancer-plan-row]').exists({ count: 1 });
    assert.dom('[data-test-rebalancer-plan-row]').includesText('plan-node');

    assert.dom('[data-test-rebalancer-drain-row]').exists({ count: 1 });
    assert
      .dom('[data-test-rebalancer-drain-row] a')
      .hasText('draining-node')
      .hasAttribute('href', /\/clients\/drain-node-id$/);
    const drainRow = find('[data-test-rebalancer-drain-row]').closest('tr');
    assert.ok(drainRow.textContent.includes('acc-7'), 'requested by');
    assert.ok(
      drainRow.textContent.includes('fragmentation above threshold'),
      'the reason'
    );

    assert.dom('[data-test-rebalancer-cooldown-row]').exists({ count: 1 });
    assert.dom('[data-test-rebalancer-backed-off]').hasText('backed off');

    assert.dom('[data-test-rebalancer-skip-row]').exists({ count: 10 });
    assert.dom('[data-test-rebalancer-skips-toggle]').hasText('Show all 12');
    assert.dom('[data-test-rebalancer-skips-dropped]').includesText('3');

    await click('[data-test-rebalancer-skips-toggle]');
    assert.dom('[data-test-rebalancer-skip-row]').exists({ count: 12 });
    assert.dom('[data-test-rebalancer-skips-toggle]').hasText('Show fewer');

    assert.dom('[data-test-rebalancer-error]').doesNotExist();
  });

  const datacenterChange = () => ({
    AllocID: 'a1b2c3d4-0000-4000-8000-000000000001',
    Namespace: 'prod',
    JobID: 'api',
    Group: 'web',
    NodeID: 'from-node-id',
    NodeName: 'from-node',
    Datacenter: 'dc1',
    ReplacementAllocID: 'e5f6a7b8-0000-4000-8000-000000000002',
    ReplacementNodeID: 'to-node-id',
    ReplacementNodeName: 'to-node',
    ReplacementDatacenter: 'dc2',
  });

  test('shows the score change of a plan with its sign', async function (assert) {
    const status = activeStatus();
    const plan = status.LastPass.Plans[0];
    status.LastPass.Plans = [-0.25, 0.5, -0.001, -0, 0].map(
      (ScoreChange, i) => ({
        ...plan,
        NodeID: `n-${i}`,
        ScoreChange,
        MaxScoreLoss: 0,
      })
    );
    serve(this, status);
    await render(hbs`<Rebalancer::StatusCard />`);

    assert
      .dom('[data-test-rebalancer-card]')
      .includesText('Score change', 'the column');
    assert.deepEqual(
      findAll('[data-test-rebalancer-plan-score]').map((e) =>
        e.textContent.trim()
      ),
      ['-0.25', '+0.50', '+0.00', '+0.00', '+0.00']
    );
  });

  test('links both nodes of a replacement in another datacenter', async function (assert) {
    const status = activeStatus();
    status.LastPass.DatacenterChanges = [datacenterChange()];
    serve(this, status);
    await render(hbs`<Rebalancer::StatusCard />`);

    assert
      .dom('[data-test-rebalancer-card]')
      .includesText('Moved to another datacenter');
    assert.dom('[data-test-rebalancer-dc-row]').exists({ count: 1 });
    assert
      .dom('[data-test-rebalancer-dc-alloc] a')
      .hasText('a1b2c3d4')
      .hasAttribute(
        'href',
        /\/allocations\/a1b2c3d4-0000-4000-8000-000000000001$/
      );
    assert
      .dom('[data-test-rebalancer-dc-job] a')
      .hasText('api')
      .hasAttribute('href', /\/jobs\/api(@|%40)prod$/);
    assert.dom('[data-test-rebalancer-dc-namespace]').hasText('prod');
    assert.dom('[data-test-rebalancer-dc-from]').includesText('dc1');
    assert
      .dom('[data-test-rebalancer-dc-from] a')
      .hasText('from-node')
      .hasAttribute('href', /\/clients\/from-node-id$/);
    assert.dom('[data-test-rebalancer-dc-to]').includesText('dc2');
    assert
      .dom('[data-test-rebalancer-dc-to] a')
      .hasText('to-node')
      .hasAttribute('href', /\/clients\/to-node-id$/);
    assert
      .dom('[data-test-rebalancer-dc-replacement] a')
      .hasText('e5f6a7b8')
      .hasAttribute(
        'href',
        /\/allocations\/e5f6a7b8-0000-4000-8000-000000000002$/
      );
  });

  test('without datacenter changes there is no table of them', async function (assert) {
    const status = activeStatus();
    status.LastPass.DatacenterChanges = [];
    serve(this, status);
    await render(hbs`<Rebalancer::StatusCard />`);

    assert.dom('[data-test-rebalancer-plan-row]').exists();
    assert.dom('[data-test-rebalancer-dc-row]').doesNotExist();
    assert
      .dom('[data-test-rebalancer-card]')
      .doesNotIncludeText('Moved to another datacenter');
  });

  test('renders a status of a server without scores and datacenter changes', async function (assert) {
    // activeStatus carries neither, as an older server.
    serve(this, activeStatus());
    await render(hbs`<Rebalancer::StatusCard />`);

    assert.dom('[data-test-rebalancer-plan-row]').exists({ count: 1 });
    assert.dom('[data-test-rebalancer-plan-score]').hasText('–');
    assert.dom('[data-test-rebalancer-dc-row]').doesNotExist();
    assert.dom('[data-test-rebalancer-error]').doesNotExist();
  });

  test('renders who asked for a drain and who drained a node in its cooldown', async function (assert) {
    const status = activeStatus();
    status.LastPass.Drains = [
      {
        NodeID: 'loop-node',
        NodeName: 'loop-node',
        StartedAt: new Date(Date.now() - 5 * minute).toISOString(),
        RequestedBy: '',
        Meta: {},
      },
    ];
    const until = new Date(Date.now() + 30 * minute).toISOString();
    const cooldown = (id, drainBy) => ({
      NodeID: id,
      NodeName: id,
      Until: until,
      DrainBy: drainBy,
    });
    status.LastPass.Cooldowns = [
      cooldown('c-token', 'acc-9'),
      cooldown('c-self', 'node:c-self'),
      cooldown('c-bare', 'c-bare'),
      cooldown('c-anon', ''),
    ];
    serve(this, status);
    await render(hbs`<Rebalancer::StatusCard />`);

    assert
      .dom('[data-test-rebalancer-drain-requested-by]')
      .hasText('rebalancer', "a drain without a requester is the loop's");

    const by = findAll('[data-test-rebalancer-cooldown-by]').map((e) =>
      e.textContent.trim()
    );
    assert.deepEqual(by, [
      'acc-9',
      "an earlier drain (the node's shutdown drain came after it)",
      'c-bare',
      '–',
    ]);
  });

  test('renders a status without a pass', async function (assert) {
    serve(this, {
      Server: 'server-1.global',
      Mode: 'off',
      Running: false,
      Config: config({ Enabled: false }),
      LastPass: null,
    });
    await render(hbs`<Rebalancer::StatusCard />`);

    assert.dom('[data-test-rebalancer-mode]').hasText('Off');
    assert.dom('[data-test-rebalancer-last-pass]').hasText('No pass yet');
    assert.dom('[data-test-ui-table]').doesNotExist();
    assert.dom('[data-test-rebalancer-error]').doesNotExist();
  });

  test('a pass with null lists and a zero time shows no tables', async function (assert) {
    serve(this, {
      Server: 'server-1.global',
      Mode: 'dry_run',
      Running: true,
      Config: config(),
      LastPass: {
        Time: '0001-01-01T00:00:00Z',
        Duration: 0,
        Error: '',
        Fragmentation: null,
        Plans: null,
        Skips: null,
        Drains: null,
        Cooldowns: null,
      },
    });
    await render(hbs`<Rebalancer::StatusCard />`);

    assert.dom('[data-test-rebalancer-mode]').hasText('Dry run');
    assert.dom('[data-test-rebalancer-last-pass]').hasText('No pass yet');
    assert.dom('[data-test-ui-table]').doesNotExist();
  });

  test('the error of the last pass is an alert', async function (assert) {
    const status = activeStatus();
    status.LastPass.Error = 'node pool scan failed';
    serve(this, status);
    await render(hbs`<Rebalancer::StatusCard />`);

    assert
      .dom('[data-test-rebalancer-pass-error]')
      .includesText('node pool scan failed');
  });

  test('a failed loop before the first pass shows the error and No pass yet', async function (assert) {
    serve(this, {
      Server: 'server-1.global',
      Mode: 'active',
      Running: true,
      Config: config(),
      LastPass: {
        Time: '0001-01-01T00:00:00Z',
        Duration: 0,
        Error: 'x',
        Fragmentation: null,
        Plans: null,
        Skips: null,
        Drains: null,
        Cooldowns: null,
      },
    });
    await render(hbs`<Rebalancer::StatusCard />`);

    assert.dom('[data-test-rebalancer-last-pass]').hasText('No pass yet');
    assert
      .dom('[data-test-rebalancer-pass-error]')
      .includesText('The rebalancer loop failed')
      .includesText('x');
  });

  test('shows a supervising mode', async function (assert) {
    serve(this, {
      Server: 'server-1.global',
      Mode: 'supervising',
      Running: true,
      Config: config({ Enabled: false }),
      LastPass: null,
    });
    await render(hbs`<Rebalancer::StatusCard />`);

    assert.dom('[data-test-rebalancer-mode]').hasText('Supervising');
  });

  test('hides on 403', async function (assert) {
    this.server.get(
      '/operator/rebalancer',
      () => new Response(403, {}, 'Permission denied')
    );
    await render(hbs`<Rebalancer::StatusCard />`);

    assert.dom('[data-test-rebalancer-card]').doesNotExist();
  });

  test('shows an error', async function (assert) {
    this.server.get(
      '/operator/rebalancer',
      () => new Response(500, {}, 'no leader')
    );
    await render(hbs`<Rebalancer::StatusCard />`);

    assert.dom('[data-test-rebalancer-card]').exists();
    assert.dom('[data-test-rebalancer-error]').includesText('no leader');
  });

  test('Refresh asks again', async function (assert) {
    let calls = 0;
    this.server.get('/operator/rebalancer', () => {
      calls++;
      const status = activeStatus();
      status.Mode = calls > 1 ? 'dry_run' : 'active';
      return status;
    });
    await render(hbs`<Rebalancer::StatusCard />`);
    assert.dom('[data-test-rebalancer-mode]').hasText('Active');

    await click('[data-test-rebalancer-refresh]');
    assert.dom('[data-test-rebalancer-mode]').hasText('Dry run');
    assert.strictEqual(calls, 2);
  });

  test('asks the region of the agent only', async function (assert) {
    serve(this, activeStatus());
    await render(hbs`<Rebalancer::StatusCard />`);

    const urls = this.server.pretender.handledRequests
      .map((r) => r.url)
      .filter((url) => url.includes('/v1/operator/rebalancer'));
    assert.strictEqual(urls.length, 1, 'one request on render');
    assert.notOk(urls[0].includes('region='), 'no region parameter');
    assert.strictEqual(findAll('[data-test-rebalancer-card]').length, 1);
  });

  test('it passes an accessibility audit', async function (assert) {
    assert.expect(1);
    const status = activeStatus();
    status.LastPass.DatacenterChanges = [datacenterChange()];
    serve(this, status);
    await render(hbs`<Rebalancer::StatusCard />`);
    await componentA11yAudit(this.element, assert);
  });
});
