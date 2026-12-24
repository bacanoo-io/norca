/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import {
  atLeastOne,
  fnv32a,
  jitterOf,
  nodeBadges,
  nodeGroupSpecSchema,
  nodeIndex,
  parseDuration,
  joinText,
  repairText,
  replacementTimes,
  scheduleWindows,
  standbyGroups,
  standbyProblem,
} from 'nomad-ui/utils/node-scaling';
import { validate } from 'nomad-ui/utils/json-schema';

const groups = [
  {
    Name: 'edge-dc1',
    Status: {
      nodes: [
        { instance: 'i-1', state: 'running', node: 'n1', ready: true },
        {
          instance: 'i-2',
          state: 'running',
          node: 'n2',
          ready: true,
          removing: 'leaving',
        },
        { instance: 'i-3', state: 'creating' },
        { instance: 'i-4', state: 'running', node: 'n4', ready: true },
      ],
      rollout: {
        replacing: [{ instance: 'i-4', reason: 'marked', phase: 'surging' }],
        outdated: ['node-1'],
      },
      strayNodes: [{ node: 'n9', name: 'x', instance: 'i-9', kind: 'foreign' }],
    },
  },
];

const labels = (index, id, name, meta) =>
  nodeBadges(index, { id, name }, meta).map((b) => b.label);

module('Unit | Utility | node-scaling', function () {
  test('the index of the nodes of the node groups', function (assert) {
    const index = nodeIndex(groups);
    assert.deepEqual(index.groups, [
      { name: 'edge-dc1', nodes: ['n1', 'n2', 'n4', 'n9'], joining: 1 },
    ]);
    assert.deepEqual(labels(index, 'n1', 'node-1'), ['Autoscaled', 'Outdated']);
    assert.deepEqual(labels(index, 'n2', 'node-2'), ['Autoscaled', 'Removing']);
    assert.deepEqual(labels(index, 'n4', 'node-4'), [
      'Autoscaled',
      'Replacing',
    ]);
    assert.deepEqual(labels(index, 'n9', 'x'), ['Unverified']);
    assert.deepEqual(
      labels(index, 'n5', 'y', {
        'norca.node_group': 'edge-dc1',
        'norca.created_by': 'nodescaler',
      }),
      ['Unverified'],
      'a node with the marks the group does not list'
    );
    assert.deepEqual(labels(index, 'n6', 'z', {}), [], 'a node added by hand');
    assert.deepEqual(labels(null, 'n1', 'node-1', {}), [], 'not loaded yet');
  });

  test('min and max of a node group are at least 1', function (assert) {
    assert.strictEqual(atLeastOne(0, 1), 1, 'a stored 0');
    assert.strictEqual(atLeastOne(3, 1), 3);
    assert.strictEqual(atLeastOne(undefined, '–'), '–');

    const count = { type: 'integer', minimum: 0 };
    const kind = {
      type: 'object',
      properties: {
        min: count,
        max: count,
        headroom_nodes: count,
        schedule: {
          type: 'object',
          additionalProperties: {
            type: 'object',
            properties: { min: count, max: count, headroom_nodes: count },
            additionalProperties: false,
          },
        },
      },
    };
    const paths = (spec, stored) =>
      validate(nodeGroupSpecSchema(kind, stored), spec).map((e) => e.path);
    const zeros = {
      min: 0,
      max: 0,
      headroom_nodes: 0,
      schedule: { night: { min: 0, max: 0, headroom_nodes: 0 } },
    };
    assert.deepEqual(paths(zeros), [
      'min',
      'max',
      'schedule.night.min',
      'schedule.night.max',
    ]);
    assert.deepEqual(paths(zeros, zeros), [], 'what is stored stays writable');
    assert.deepEqual(
      paths(zeros, { min: 1, max: 0, schedule: { day: { min: 0 } } }),
      ['min', 'schedule.night.min', 'schedule.night.max'],
      'only the fields that are stored with a 0'
    );
    assert.ok(
      validate(nodeGroupSpecSchema(kind), { min: 0 })[0].message.includes(
        'a node group always has one node, which shows what its machines are'
      )
    );
    assert.strictEqual(nodeGroupSpecSchema(null), null, 'no schema');
  });

  test('the repair and the join of a node group', function (assert) {
    assert.expect(33);
    const retryAfter = {
      type: 'string',
      pattern: '^([0-9]+(s|m|h|d))+$',
    };
    const schema = nodeGroupSpecSchema({
      type: 'object',
      properties: {
        repair: { type: 'object', properties: { retry_after: retryAfter } },
        join: { type: 'object', properties: { retry_after: retryAfter } },
      },
    });
    for (const block of ['repair', 'join']) {
      const problems = (after) =>
        validate(schema, { [block]: { retry_after: after } });
      for (const after of ['10m', '600s', '1h30m', '24h', '1d'])
        assert.deepEqual(problems(after), [], after);
      for (const after of ['9m', '25h', '2d', '0s']) {
        assert.strictEqual(problems(after).length, 1, after);
        assert.ok(
          problems(after)[0].message.includes('from 10m to 24h'),
          after
        );
      }
      assert.strictEqual(problems('later').length, 1);
    }

    assert.strictEqual(
      repairText({}),
      'after 15m; again 1h after a replacement that failed'
    );
    assert.strictEqual(
      repairText({ repair: { after: '20m', retry_after: '10m' } }),
      'after 20m; again 10m after a replacement that failed'
    );
    assert.strictEqual(repairText({ repair: { enabled: false } }), 'off');
    assert.strictEqual(
      joinText({}),
      'stops after 3 in a row; tries one again each 1h'
    );
    assert.strictEqual(
      joinText({ join: { max_failures: 5, retry_after: '10m' } }),
      'stops after 5 in a row; tries one again each 10m'
    );
  });

  test('the windows of a schedule', function (assert) {
    const [day, night] = scheduleWindows({
      schedule: {
        night: { start: '0 20 * * *', duration: '10h', min: 0 },
        day: {
          start: '0 6 * * *',
          end: '0 20 * * *',
          headroom_nodes: 0,
          headroom_percent: 12.5,
        },
      },
    });
    assert.strictEqual(day.until, 'until 0 20 * * *');
    assert.strictEqual(day.min, '–');
    assert.strictEqual(day.headroomNodes, 0);
    assert.strictEqual(day.headroomPercent, '12.5 %');
    assert.strictEqual(night.until, 'for 10h');
    assert.strictEqual(night.min, 1);
    assert.strictEqual(night.headroomNodes, '–');
    assert.deepEqual(scheduleWindows({}), []);
  });

  test('the groups that a node stands by for', function (assert) {
    assert.deepEqual(
      standbyGroups({ 'norca.scale_standby': ' workers, batch,,workers' }),
      ['workers', 'batch']
    );
    assert.deepEqual(standbyGroups({}), []);
    const spec = { pool: 'default', datacenter: 'dc1' };
    const node = { ...spec, ready: true, meta: {} };
    assert.strictEqual(standbyProblem(node, spec), '');
    assert.ok(
      standbyProblem({ ...node, pool: 'gpu' }, spec).includes('pool default')
    );
    assert.ok(
      standbyProblem({ ...node, ready: false }, spec).includes('not ready')
    );
    assert.ok(
      standbyProblem(
        { ...node, meta: { 'norca.node_group': 'workers' } },
        spec
      ).includes('provider')
    );
  });

  test('durations of the NodeGroup schema', function (assert) {
    assert.strictEqual(parseDuration('45d'), 45 * 86400e3);
    assert.strictEqual(parseDuration('1h30m'), 5400e3);
    assert.strictEqual(parseDuration('soon'), 0);
  });

  test('the hash and the jitter are those of the operator', function (assert) {
    // The values of hash/fnv New32a and jitterOf of norca-nodescaler.
    assert.strictEqual(fnv32a('ng-scaled-1-1'), 1545920931);
    assert.strictEqual(fnv32a('workers-dc1-3-2'), 3270832022);
    assert.strictEqual(jitterOf('ng-scaled-1-1'), 0.0931);
  });

  test('when a node is replaced by its age', function (assert) {
    const created = Date.parse('2026-01-01T00:00:00Z');
    const meta = {
      'norca.created_at': '2026-01-01T00:00:00Z',
      'norca.cert_expires': '2026-03-02T00:00:00Z',
    };
    const t = replacementTimes(meta, null, 'ng-scaled-1-1');
    assert.strictEqual(t.hard.getTime(), created + 55 * 86400e3);
    assert.strictEqual(
      t.soft.getTime(),
      created + 45 * 86400e3 * (1 - 0.15 * jitterOf('ng-scaled-1-1'))
    );
    const t2 = replacementTimes(
      meta,
      { rolling: { max_node_age: '10d', jitter: '0%' } },
      'a'
    );
    assert.strictEqual(t2.soft.getTime(), created + 10 * 86400e3);
  });
});
