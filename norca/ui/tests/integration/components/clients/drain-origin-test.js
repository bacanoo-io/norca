/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import { module, test } from 'qunit';
import { setupRenderingTest } from 'ember-qunit';
import { render } from '@ember/test-helpers';
import { hbs } from 'ember-cli-htmlbars';
import { componentA11yAudit, STRICT } from 'nomad-ui/tests/helpers/a11y-audit';

module('Integration | Component | clients/drain-origin', function (hooks) {
  setupRenderingTest(hooks);

  test('a rebalancer drain shows the badge and the rebalance details', async function (assert) {
    this.lastDrain = {
      accessorID: 'rebalancer',
      isRebalance: true,
      reason: 'fragmentation above threshold',
      fragmentation: '0.41',
      scope: 'datacenter',
      requestedBy: 'acc-1',
      cancelReason: 'node protected: norca.rebalance.protect = "true"',
    };
    await render(
      hbs`<Clients::DrainOrigin @lastDrain={{this.lastDrain}} @nodeId="n-1" />`
    );
    assert.dom('[data-test-drain-origin-rebalancer]').hasText('rebalancer');
    assert
      .dom('[data-test-drain-origin]')
      .includesText('fragmentation above threshold');
    assert.dom('[data-test-drain-origin]').includesText('fragmentation 0.41');
    assert.dom('[data-test-drain-origin]').includesText('scope datacenter');
    assert
      .dom('[data-test-drain-origin]')
      .hasText(
        'rebalancer fragmentation above threshold, fragmentation 0.41, scope datacenter, requested by acc-1 (canceled: node protected: norca.rebalance.protect = "true")'
      );
    assert.dom('[data-test-drain-origin]').includesText('requested by acc-1');
    assert
      .dom('[data-test-drain-origin]')
      .includesText('node protected: norca.rebalance.protect = "true"');
    await componentA11yAudit(this.element, assert, STRICT);
  });

  test('a rebalancer drain without a requester or cancel reason omits them', async function (assert) {
    this.lastDrain = {
      accessorID: 'rebalancer',
      isRebalance: true,
      reason: 'r',
      requestedBy: null,
      cancelReason: null,
    };
    await render(
      hbs`<Clients::DrainOrigin @lastDrain={{this.lastDrain}} @nodeId="n-1" />`
    );
    assert.dom('[data-test-drain-origin]').doesNotIncludeText('requested by');
    assert.dom('[data-test-drain-origin-cancel]').doesNotExist();
  });

  test('an operator drain shows who started it', async function (assert) {
    this.lastDrain = { accessorID: 'ops-acc', isRebalance: false };
    await render(
      hbs`<Clients::DrainOrigin @lastDrain={{this.lastDrain}} @nodeId="n-1" />`
    );
    assert.dom('[data-test-drain-origin]').hasText('started by ops-acc');
    assert.dom('[data-test-drain-origin-rebalancer]').doesNotExist();
  });

  test("the node's own shutdown drain is told from another node's mark", async function (assert) {
    this.lastDrain = { accessorID: 'node:n-1', isRebalance: false };
    await render(
      hbs`<Clients::DrainOrigin @lastDrain={{this.lastDrain}} @nodeId="n-1" />`
    );
    assert
      .dom('[data-test-drain-origin]')
      .hasText('started by the node itself (shutdown drain)');

    this.set('lastDrain', { accessorID: 'node:n-2', isRebalance: false });
    assert.dom('[data-test-drain-origin]').hasText('started by node:n-2');
  });

  test('an empty accessor is an unknown caller', async function (assert) {
    this.lastDrain = { accessorID: '', isRebalance: false };
    await render(
      hbs`<Clients::DrainOrigin @lastDrain={{this.lastDrain}} @nodeId="n-1" />`
    );
    assert
      .dom('[data-test-drain-origin]')
      .hasText('started by an unknown caller');
    await componentA11yAudit(this.element, assert, STRICT);
  });
});
