/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { setupTest } from 'ember-qunit';
import { matchesTopics } from 'nomad-ui/services/event-stream';

const flush = () => new Promise((resolve) => setTimeout(resolve, 10));

// Serves one scripted NDJSON body per request and records the URLs. With
// `only`, requests whose URL does not contain it stay pending (connections
// that are replaced before they are read).
function stubRequests(service, bodies, only) {
  const calls = [];
  service.request = (url, init) => {
    calls.push(url);
    if (only && !url.includes(only)) return new Promise(() => {});
    const body = bodies.shift();
    if (body === undefined) return new Promise(() => {});
    return Promise.resolve({
      status: 200,
      ok: true,
      body: null,
      text: () =>
        init.signal.aborted ? Promise.resolve('') : Promise.resolve(body),
    });
  };
  return calls;
}

module('Unit | Service | event-stream', function (hooks) {
  setupTest(hooks);

  hooks.beforeEach(function () {
    this.service = this.owner.lookup('service:event-stream');
    this.service.enabled = true;
  });

  hooks.afterEach(function () {
    for (const { connection } of this.service.connections.values())
      connection.stop();
  });

  test('matchesTopics understands topics, keys and wildcards', function (assert) {
    const event = { Topic: 'Job', Key: 'web' };
    assert.true(matchesTopics(event, ['Job']));
    assert.true(matchesTopics(event, ['Job:web']));
    assert.false(matchesTopics(event, ['Job:api']));
    assert.false(matchesTopics(event, ['Node']));
    assert.true(matchesTopics(event, ['*']));
  });

  test('matchesTopics compares the filter keys as the servers do', function (assert) {
    const kind = 'db.example.com/PostgresCluster';
    const object = {
      Topic: 'CustomObject',
      Key: `${kind}/billing`,
      FilterKeys: [kind],
    };
    assert.true(matchesTopics(object, [`CustomObject:${kind}`]));
    assert.true(matchesTopics(object, [`CustomObject:${kind}/billing`]));
    assert.true(matchesTopics(object, [`*:${kind}`]));
    assert.false(matchesTopics(object, [`CustomObject:${kind}/reports`]));
    assert.false(matchesTopics(object, ['CustomObject:db.example.com/Post']));
    assert.false(matchesTopics(object, [`Secret:${kind}`]));

    const allocation = {
      Topic: 'Allocation',
      Key: 'a1',
      FilterKeys: ['web', 'd1'],
    };
    assert.true(matchesTopics(allocation, ['Job:web', 'Allocation:web']));
    assert.false(matchesTopics(allocation, ['Job:web', 'Allocation:api']));
    assert.true(
      matchesTopics({ ...allocation, FilterKeys: null }, ['Allocation:a1'])
    );
    assert.false(
      matchesTopics({ ...allocation, FilterKeys: null }, ['Allocation:web'])
    );
  });

  test('subscribers of a namespace share one connection with the union of their topics', async function (assert) {
    const calls = stubRequests(this.service, []);
    const off1 = this.service.subscribe({ topics: ['Job'], namespace: 'web' });
    const off2 = this.service.subscribe({
      topics: ['Node', 'Job'],
      namespace: 'web',
    });
    await flush();

    assert.strictEqual(this.service.connections.size, 1);
    assert.ok(
      calls[calls.length - 1].includes('topic=Job&topic=Node'),
      'the connection subscribes to the union'
    );

    off2();
    off1();
    await flush();
    assert.strictEqual(
      this.service.connections.size,
      0,
      'the last unsubscribe closes it'
    );
    assert.strictEqual(this.service.stateFor('web'), 'closed');
  });

  test('events are dispatched to the matching subscribers and kept as recent events', async function (assert) {
    stubRequests(
      this.service,
      [
        '{"Index":10,"Events":[{"Topic":"Job","Key":"web","Type":"JobRegistered"},{"Topic":"Node","Key":"n1","Type":"NodeRegistration"}]}\n',
      ],
      'topic=Job&topic=Node'
    );
    const jobEvents = [];
    const nodeEvents = [];
    this.service.subscribe({
      topics: ['Job'],
      namespace: 'web',
      onEvents: (e) => jobEvents.push(...e),
    });
    this.service.subscribe({
      topics: ['Node'],
      namespace: 'web',
      onEvents: (e) => nodeEvents.push(...e),
    });
    await flush();

    assert.deepEqual(
      jobEvents.map((e) => e.Key),
      ['web']
    );
    assert.deepEqual(
      nodeEvents.map((e) => e.Key),
      ['n1']
    );
    assert.deepEqual(
      this.service.recentEvents.map((e) => e.Key),
      ['n1', 'web'],
      'recent events, newest first'
    );
  });

  test('what the garbage collection deletes reaches the subscribers, but is no recent event', async function (assert) {
    stubRequests(this.service, [
      '{"Index":10,"Events":[{"Topic":"Allocation","Key":"a1","Type":"AllocationUpdated"}]}\n' +
        '{"Index":11,"Events":[{"Topic":"Allocation","Key":"a2","Type":"AllocationDeleted"},{"Topic":"Evaluation","Key":"e2","Type":"EvaluationDeleted"},{"Topic":"Deployment","Key":"d2","Type":"DeploymentDeleted"}]}\n',
    ]);
    const events = [];
    this.service.subscribe({
      topics: ['*'],
      onEvents: (e) => events.push(...e),
    });
    await flush();

    assert.deepEqual(
      events.map((e) => e.Key),
      ['a1', 'a2', 'e2', 'd2']
    );
    assert.deepEqual(
      this.service.recentEvents.map((e) => e.Key),
      ['a1']
    );
  });

  test('resync asks every subscriber to refetch and continues after the oldest state', async function (assert) {
    this.service.enabled = false; // no connection needed for this one
    this.service.subscribe({
      topics: ['Job'],
      namespace: 'web',
      onResync: () => 30,
    });
    this.service.subscribe({
      topics: ['Node'],
      namespace: 'web',
      onResync: () => Promise.resolve(20),
    });
    this.service.subscribe({
      topics: ['Node'],
      namespace: 'other',
      onResync: () => 5,
    });

    const index = await this.service.resync('web');
    assert.strictEqual(index, 20);
  });

  test('it does nothing while disabled', async function (assert) {
    this.service.enabled = false;
    const calls = stubRequests(this.service, []);
    this.service.subscribe({ topics: ['Job'] });
    await flush();
    assert.strictEqual(calls.length, 0);
  });
});
