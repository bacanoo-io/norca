/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import { module, test } from 'qunit';
import { setupRenderingTest } from 'ember-qunit';
import { render } from '@ember/test-helpers';
import { hbs } from 'ember-cli-htmlbars';
import { setupMirage } from 'ember-cli-mirage/test-support';
import { Response } from 'miragejs';
import { collection } from 'nomad-ui/mirage/norca/util';
import { setEditorText } from 'nomad-ui/tests/helpers/norca';
import { componentA11yAudit, STRICT } from 'nomad-ui/tests/helpers/a11y-audit';

const count = { type: 'integer', minimum: 0 };

const kind = {
  Group: 'norca.io',
  Kind: 'NodeGroup',
  Namespaced: false,
  Schema: JSON.stringify({
    properties: {
      spec: {
        type: 'object',
        properties: {
          pool: { type: 'string' },
          datacenter: { type: 'string' },
          min: count,
          max: count,
          headroom_nodes: count,
          schedule: {
            type: 'object',
            additionalProperties: {
              type: 'object',
              properties: {
                start: { type: 'string' },
                duration: { type: 'string' },
                min: count,
                max: count,
                headroom_nodes: count,
                headroom_percent: { type: 'number' },
              },
              additionalProperties: false,
            },
          },
        },
      },
    },
  }),
};

const group = (spec = {}, status = {}) => ({
  Group: 'norca.io',
  Kind: 'NodeGroup',
  Name: 'workers',
  Generation: 1,
  ModifyIndex: 10,
  Spec: { pool: 'default', datacenter: 'dc1', max: 5, ...spec },
  Status: status,
});

const stub = (id, more = {}) => ({
  ID: id,
  Name: `name-of-${id}`,
  NodePool: 'default',
  Datacenter: 'dc1',
  Status: 'ready',
  SchedulingEligibility: 'eligible',
  Drain: false,
  Drivers: {},
  ...more,
});

const json = (body) => new Response(200, {}, JSON.stringify(body));

module('Integration | Component | node group', function (hooks) {
  setupRenderingTest(hooks);
  setupMirage(hooks);

  hooks.beforeEach(function () {
    this.owner.lookup('service:token').set('aclEnabled', false);
    this.nodeFilters = [];
    this.serve = ({ statics = [], own = [], allocations = [] }) => {
      server.get('/nodes', (schema, { queryParams }) => {
        this.nodeFilters.push(queryParams.filter);
        return json(
          queryParams.filter.includes('norca.scale_standby') ? statics : own
        );
      });
      server.get('/allocations', (schema, { queryParams }) => {
        this.allocationQuery = queryParams;
        return json(allocations);
      });
    };
  });

  const items = '[data-test-node-group-standby-items]';

  test('the standby counts the nodes without work, the static ones too', async function (assert) {
    this.object = group(
      { headroom_nodes: 3, headroom_percent: 10 },
      { nodes: [{ node: 'own-1' }, { node: 'own-2' }, { node: 'own-3' }] }
    );
    this.serve({
      statics: [
        stub('static-1'),
        stub('static-2'),
        stub('static-down', { Status: 'down' }),
        stub('static-draining', { Drain: true }),
        stub('static-far', { Datacenter: 'dc2' }),
      ],
      own: [
        stub('own-1'),
        stub('own-2'),
        stub('own-3', { Drivers: { docker: { Detected: true } } }),
        stub('unverified'),
      ],
      allocations: [
        { NodeID: 'static-1', JobType: 'service' },
        { NodeID: 'static-2', JobType: 'system' },
        { NodeID: 'own-1', JobType: 'sysbatch' },
        { NodeID: 'own-2', JobType: 'batch' },
      ],
    });
    await render(hbs`<Objects::NodeGroupStandby @object={{this.object}} />`);
    assert
      .dom(items)
      .hasText(
        'Nodes wanted 3 Free capacity wanted 10 % Standing ready 2 Static nodes that count 2'
      );
    assert.dom('[data-test-static-node]').exists({ count: 2 });
    assert
      .dom('[data-test-static-node="static-1"]')
      .hasText('name-of-static-1');
    assert.dom('[data-test-node-group-standby-bound]').doesNotExist();
    assert.strictEqual(this.allocationQuery.namespace, '*');
    assert.notOk(this.allocationQuery.filter.includes('own-3'));
    await componentA11yAudit(this.element, assert, STRICT);
  });

  test('a token that sees some of the jobs only gets a bound', async function (assert) {
    this.owner.lookup('service:token').set('aclEnabled', true);
    this.object = group({ headroom_nodes: 1 });
    this.serve({ statics: [stub('static-1')] });
    await render(hbs`<Objects::NodeGroupStandby @object={{this.object}} />`);
    assert.dom(items).includesText('Standing ready at most 1');
    assert.dom('[data-test-node-group-standby-bound]').exists();
  });

  test('a token without the right to read nodes gets no number and no name', async function (assert) {
    this.object = group({ headroom_nodes: 1 });
    server.get('/nodes', () => new Response(403, {}, 'Permission denied'));
    await render(hbs`<Objects::NodeGroupStandby @object={{this.object}} />`);
    assert
      .dom(items)
      .includesText('Standing ready needs the right to read nodes')
      .includesText('Static nodes that count needs the right to read nodes');
    assert.dom('[data-test-static-node]').doesNotExist();
  });

  test('a group without a headroom asks for no allocations', async function (assert) {
    this.object = group();
    this.serve({ statics: [stub('static-1')] });
    await render(hbs`<Objects::NodeGroupStandby @object={{this.object}} />`);
    assert
      .dom(items)
      .includesText('Standing ready no nodes are wanted')
      .includesText('Static nodes that count 1');
    assert.strictEqual(this.allocationQuery, undefined);
    assert.strictEqual(this.nodeFilters.length, 1);
  });

  test('the page of a group shows min from 1 and the windows with their headroom', async function (assert) {
    this.serve({});
    this.object = group({
      min: 0,
      enforce: true,
      schedule: {
        day: { start: '0 6 * * *', duration: '12h', headroom_nodes: 4 },
      },
    });
    await render(hbs`<Objects::NodeGroup @object={{this.object}} />`);
    assert
      .dom('[data-test-node-group-summary]')
      .includesText('Scale not decided yet')
      .includesText('Min / max 1 / 5')
      .includesText('after 15m; again 1h after a replacement that failed');
    assert.dom('[data-test-window="day"]').exists();
    assert
      .dom('[data-test-node-group-schedule] tbody tr')
      .hasText('day 0 6 * * * for 12h – – 4 –');
    assert
      .dom(items)
      .includesText('Nodes wanted 0, or what an active window says');
    await componentA11yAudit(this.element, assert, STRICT);

    this.set('object', group({ min: 2 }));
    assert.dom('[data-test-node-group-summary]').includesText('Scale 2');
    assert.dom('[data-test-node-group-schedule]').doesNotExist();
  });

  test('the object page says what the reasons of a held repair mean', async function (assert) {
    this.serve({});
    collection(server.db, 'norcaObjectKinds').insert(kind);
    const held = (reason, status = 'True') => ({
      conditions: [
        { type: 'RepairHeld', status, reason, message: 'a message' },
      ],
    });
    const objects = collection(server.db, 'norcaObjects');
    const help = {
      TooManyDown: 'replaced one at a time',
      ReplacementFailed: 'The next one takes its place at the time',
      NotReplaced: 'none can be replaced now',
    };
    objects.insert({ ...group(), Events: [] });
    for (const [reason, text] of Object.entries(help)) {
      objects.update({ Name: 'workers' }, { Status: held(reason) });
      await render(
        hbs`<Objects::Detail @group="norca.io" @kind="NodeGroup" @name="workers" />`
      );
      assert
        .dom('[data-test-object-conditions]')
        .includesText(reason)
        .includesText('a message');
      assert.dom('[data-test-condition-help]').includesText(text);
    }
    assert.dom('[data-test-node-group-standby]').exists();
    await componentA11yAudit(this.element, assert, STRICT);

    objects.update({ Name: 'workers' }, { Status: held('NotHeld', 'False') });
    await render(
      hbs`<Objects::Detail @group="norca.io" @kind="NodeGroup" @name="workers" />`
    );
    assert.dom('[data-test-condition-help]').doesNotExist();
  });

  test('the editor takes min and max from 1, a headroom in a window, and has hints', async function (assert) {
    this.kind = kind;
    this.noop = () => {};
    const bad = {
      min: 0,
      schedule: { day: { start: '0 6 * * *', duration: '12h', max: 0 } },
    };
    this.object = group({
      min: 1,
      schedule: {
        day: {
          start: '0 6 * * *',
          duration: '12h',
          headroom_nodes: 2,
          headroom_percent: 20,
        },
      },
    });
    const editor = hbs`<Objects::Editor @kind={{this.kind}} @object={{this.object}} @onSaved={{this.noop}} @onClose={{this.noop}} />`;
    await render(editor);
    assert.dom('[data-test-editor-problem]').doesNotExist();
    for (const field of [
      'min',
      'max',
      'replicas',
      'headroom_nodes',
      'repair.retry_after',
      'join.retry_after',
    ])
      assert.dom(`[data-test-object-hint="${field}"]`).exists();
    await componentA11yAudit(this.element, assert, STRICT);

    const text = (spec) => JSON.stringify({ Name: 'workers', Spec: spec });
    const badSpec = { ...this.object.Spec, ...bad };
    await setEditorText(text(badSpec));
    assert.dom('[data-test-editor-problem]').exists({ count: 2 });
    assert
      .dom('[data-test-editor-problems]')
      .includesText('Spec.min: must be at least 1: a node group always has one')
      .includesText('Spec.schedule.day.max: must be at least 1');

    // A new group.
    await render(
      hbs`<Objects::Editor @kind={{this.kind}} @onSaved={{this.noop}} @onClose={{this.noop}} />`
    );
    await setEditorText(text({ ...badSpec, schedule: {} }));
    assert.dom('[data-test-editor-problem]').exists({ count: 1 });

    // A group that was stored with a 0 stays writable.
    this.object = group(bad);
    await render(editor);
    assert.dom('[data-test-editor-problem]').doesNotExist();
  });

  test('the page of a node shows the groups it stands by for', async function (assert) {
    collection(server.db, 'norcaObjectKinds').insert(kind);
    collection(server.db, 'norcaObjects').insert(group());
    this.node = {
      nodePool: 'default',
      datacenter: 'dc1',
      status: 'ready',
      isEligible: true,
      isDraining: false,
      meta: { raw: { 'norca.scale_standby': 'workers, typo' } },
    };
    await render(hbs`<Clients::ScaleStandbyCard @node={{this.node}} />`);
    assert.dom('[data-test-scale-standby="workers"]').includesText('stands by');
    assert.dom('[data-test-scale-standby="workers"] a').exists();
    assert
      .dom('[data-test-scale-standby="typo"]')
      .includesText('there is no such group');
    await componentA11yAudit(this.element, assert, STRICT);

    this.set('node', { ...this.node, isEligible: false });
    assert
      .dom('[data-test-scale-standby="workers"]')
      .includesText('does not count: the node is not ready and eligible');

    this.set('node', { ...this.node, meta: { raw: {} } });
    assert.dom('[data-test-scale-standby-card]').doesNotExist();
  });

  test('the page of a node says no more than the names without the right to read groups', async function (assert) {
    server.get(
      '/objects/:group/:kind',
      () => new Response(403, {}, 'Permission denied')
    );
    this.node = { meta: { raw: { 'norca.scale_standby': 'workers' } } };
    await render(hbs`<Clients::ScaleStandbyCard @node={{this.node}} />`);
    assert
      .dom('[data-test-scale-standby="workers"]')
      .hasText('workers not known');
    assert.dom('[data-test-scale-standby="workers"] a').doesNotExist();
  });
});
