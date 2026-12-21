/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { setupTest } from 'ember-qunit';

module('Unit | Model | drain metadata', function (hooks) {
  setupTest(hooks);

  function make(owner, attrs) {
    const store = owner.lookup('service:store');
    return store.createRecord('node', { lastDrain: attrs }).lastDrain;
  }

  test('isRebalance needs both the rebalancer accessor and the meta mark', function (assert) {
    const mark = { 'norca.rebalance': 'true' };
    assert.true(
      make(this.owner, { accessorID: 'rebalancer', meta: mark }).isRebalance
    );
    assert.false(
      make(this.owner, { accessorID: 'acc-1', meta: mark }).isRebalance,
      'another accessor'
    );
    assert.false(
      make(this.owner, { accessorID: 'rebalancer', meta: {} }).isRebalance,
      'no mark'
    );
    assert.false(
      make(this.owner, { accessorID: 'rebalancer' }).isRebalance,
      'no meta at all'
    );
  });

  test('the getters read the rebalance meta keys, null when missing', function (assert) {
    const d = make(this.owner, {
      accessorID: 'rebalancer',
      meta: {
        'norca.rebalance': 'true',
        'norca.rebalance.reason': 'fragmentation above threshold',
        'norca.rebalance.fragmentation': '0.41',
        'norca.rebalance.scope': 'datacenter',
        'norca.rebalance.cancel_reason': 'node protected',
        'norca.rebalance.requested_by': 'acc-1',
      },
    });
    assert.equal(d.reason, 'fragmentation above threshold');
    assert.equal(d.fragmentation, '0.41');
    assert.equal(d.scope, 'datacenter');
    assert.equal(d.cancelReason, 'node protected');
    assert.equal(d.requestedBy, 'acc-1');

    const e = make(this.owner, { accessorID: 'x' });
    assert.strictEqual(e.reason, null);
    assert.strictEqual(e.fragmentation, null);
    assert.strictEqual(e.scope, null);
    assert.strictEqual(e.cancelReason, null);
    assert.strictEqual(e.requestedBy, null);
  });
});
