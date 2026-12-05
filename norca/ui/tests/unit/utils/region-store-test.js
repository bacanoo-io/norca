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

  test('the region data goes, the ACL records and what the token service holds stay', function (assert) {
    const store = this.store;
    const token = this.owner.lookup('service:token');
    token.keepACLRecords(store.peekRecord('token', 'token-1'), [
      store.peekRecord('policy', 'policy-1'),
      store.peekRecord('policy', 'policy-2'),
    ]);
    // A fragment of the allocation is materialized.
    assert.ok(store.peekRecord('allocation', 'alloc-1').resources);

    unloadRegionData(store, token);

    assert.strictEqual(store.peekAll('job').length, 0, 'jobs dropped');
    assert.strictEqual(
      store.peekAll('allocation').length,
      0,
      'allocations dropped'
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
      ['policy-2']
    );
    assert.deepEqual(
      token.selfTokenPolicies.map((p) => p.id),
      ['policy-1', 'policy-2']
    );
    assert.deepEqual(token.selfTokenPolicies[0].rulesJSON.Namespaces, [
      { Name: 'default', Capabilities: ['submit-job'] },
    ]);
    assert.notOk(
      token.selfTokenPolicies.some((p) => p.isDestroying),
      'the policies are live records'
    );

    // A second switch works the same way.
    unloadRegionData(store, token);
    assert.strictEqual(token.selfToken, store.peekRecord('token', 'token-1'));
    assert.strictEqual(token.selfToken.type, 'client');
  });

  test('without a token the service keeps what it fetched', function (assert) {
    const token = this.owner.lookup('service:token');
    unloadRegionData(this.store, token);
    assert.strictEqual(token.restoredSelfToken, undefined);
    assert.strictEqual(token.restoredPolicies, undefined);
    assert.ok(this.store.peekRecord('policy', 'policy-1'), 'policies kept');

    token.keepACLRecords(null, []);
    token.reset();
    assert.strictEqual(token.restoredSelfToken, undefined, 'reset clears');
  });
});
