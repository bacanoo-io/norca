/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { setupTest } from 'ember-qunit';
import { unloadRegionData } from 'nomad-ui/utils/region-store';

module('Unit | Utility | region-store', function (hooks) {
  setupTest(hooks);

  hooks.beforeEach(function () {
    this.store = this.owner.lookup('service:store');
    this.token = this.owner.lookup('service:token');
    this.store.push({
      data: [
        {
          id: 'policy-1',
          type: 'policy',
          attributes: {
            name: 'policy-1',
            rulesJSON: {
              Namespaces: [{ Name: 'default', Capabilities: ['submit-job'] }],
            },
          },
        },
        {
          id: 'policy-2',
          type: 'policy',
          attributes: { name: 'policy-2', rulesJSON: { Namespaces: [] } },
        },
        {
          id: 'other-policy',
          type: 'policy',
          attributes: { name: 'other-policy', rulesJSON: {} },
        },
        {
          id: 'anonymous',
          type: 'policy',
          attributes: { name: 'anonymous', rulesJSON: {} },
        },
        {
          id: 'role-1',
          type: 'role',
          attributes: { name: 'role-1' },
          relationships: {
            policies: { data: [{ id: 'policy-2', type: 'policy' }] },
          },
        },
        {
          id: 'token-1',
          type: 'token',
          attributes: {
            name: 'self',
            type: 'client',
            expirationTime: new Date('2030-01-01T00:00:00Z'),
          },
          relationships: {
            policies: { data: [{ id: 'policy-1', type: 'policy' }] },
            roles: { data: [{ id: 'role-1', type: 'role' }] },
          },
        },
        {
          id: 'token-other',
          type: 'token',
          attributes: { name: 'someone else', type: 'client' },
        },
        {
          id: 'github',
          type: 'auth-method',
          attributes: { name: 'github' },
        },
        {
          id: '["web","default"]',
          type: 'job',
          attributes: { name: 'web', plainId: 'web' },
        },
        {
          id: 'alloc-1',
          type: 'allocation',
          attributes: { name: 'web.web[0]', resources: { cpu: 100 } },
        },
      ],
    });
  });

  function holdSelfToken(store, token) {
    // policy-2 comes through role-1, as fetchSelfTokenPolicies returns it.
    token.keepACLRecords(store.peekRecord('token', 'token-1'), [
      store.peekRecord('policy', 'policy-1'),
      store.peekRecord('policy', 'policy-2'),
    ]);
  }

  test('only the signed-in token, its roles and its policies stay', function (assert) {
    const { store, token } = this;
    holdSelfToken(store, token);
    // A fragment of the allocation is materialized.
    assert.ok(store.peekRecord('allocation', 'alloc-1').resources);

    unloadRegionData(store, token);

    assert.strictEqual(store.peekAll('job').length, 0, 'jobs dropped');
    assert.strictEqual(store.peekAll('allocation').length, 0, 'allocs dropped');
    assert.notOk(
      store.peekRecord('token', 'token-other'),
      'other token dropped'
    );
    assert.notOk(
      store.peekRecord('policy', 'other-policy'),
      'a policy the token does not hold is dropped'
    );
    assert.notOk(
      store.peekRecord('auth-method', 'github'),
      'auth methods dropped'
    );

    const self = store.peekRecord('token', 'token-1');
    assert.ok(self, 'the token is in the store');
    assert.strictEqual(token.selfToken, self, 'the service holds the record');
    assert.strictEqual(self.type, 'client');
    assert.strictEqual(
      self.expirationTime.toISOString(),
      '2030-01-01T00:00:00.000Z'
    );
    assert.deepEqual(self.hasMany('policies').ids(), ['policy-1']);
    assert.deepEqual(self.hasMany('roles').ids(), ['role-1']);
    assert.deepEqual(
      store.peekRecord('role', 'role-1').hasMany('policies').ids(),
      ['policy-2'],
      'the role keeps its policy'
    );
    assert.deepEqual(
      token.selfTokenPolicies.map((p) => p.id),
      ['policy-1', 'policy-2'],
      'the token policy and the role policy are held'
    );
    assert.deepEqual(token.selfTokenPolicies[0].rulesJSON.Namespaces, [
      { Name: 'default', Capabilities: ['submit-job'] },
    ]);
    assert.notOk(
      token.selfTokenPolicies.some((p) => p.isDestroying),
      'the policies are live records'
    );
    assert.strictEqual(token.restoredRecords.length, 4, 'pushed back: 4');

    // A second switch works the same way.
    unloadRegionData(store, token);
    assert.strictEqual(token.selfToken, store.peekRecord('token', 'token-1'));
    assert.strictEqual(token.selfToken.type, 'client');
  });

  test('an unsaved edit is not taken over as the saved value', function (assert) {
    const { store, token } = this;
    holdSelfToken(store, token);
    store.peekRecord('token', 'token-1').set('type', 'management');

    unloadRegionData(store, token);

    assert.strictEqual(token.selfToken.type, 'client', 'the saved type');
    assert.notOk(token.selfToken.hasDirtyAttributes, 'nothing unsaved');
  });

  test('without a token the anonymous policy stays', function (assert) {
    const { store, token } = this;
    token.keepACLRecords(undefined, [store.peekRecord('policy', 'anonymous')]);

    unloadRegionData(store, token);

    assert.strictEqual(token.restoredSelfToken, undefined, 'no token kept');
    assert.deepEqual(
      token.selfTokenPolicies.map((p) => p.id),
      ['anonymous']
    );
    assert.notOk(store.peekRecord('policy', 'policy-1'), 'others dropped');
  });

  test('a held record that is gone is not restored as null', function (assert) {
    const { store, token } = this;
    const self = store.peekRecord('token', 'token-1');
    const policy = store.peekRecord('policy', 'policy-1');
    token.keepACLRecords(self, [policy]);
    // Unloaded behind the service's back, as during a sign-in in flight.
    self.unloadRecord();
    policy.unloadRecord();

    unloadRegionData(store, token);

    assert.strictEqual(
      token.restoredSelfToken,
      undefined,
      'undefined, not null'
    );
    assert.deepEqual(token.restoredPolicies, [], 'no dead policy held');

    token.reset();
    assert.strictEqual(token.selfToken, null, 'signed out: no token');
    assert.deepEqual(token.selfTokenPolicies, [], 'signed out: no policies');
    assert.deepEqual(token.restoredRecords, [], 'reset clears');
  });
});
