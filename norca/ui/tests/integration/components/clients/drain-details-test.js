/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import { module, test } from 'qunit';
import { setupRenderingTest } from 'ember-qunit';
import { render, click } from '@ember/test-helpers';
import { hbs } from 'ember-cli-htmlbars';
import { componentA11yAudit } from 'nomad-ui/tests/helpers/a11y-audit';

const REBALANCE_MESSAGE =
  'Forcing takes the drain over from the rebalancer and stops the remaining allocations regardless of their disruption budget. Force drain?';

module('Integration | Component | clients/drain-details', function (hooks) {
  setupRenderingTest(hooks);

  function client(lastDrain) {
    return {
      id: 'n-1',
      drainStrategy: {
        isForced: false,
        hasNoDeadline: true,
        ignoreSystemJobs: false,
      },
      completeAllocations: [],
      migratingAllocations: [],
      runningAllocations: [],
      lastDrain,
    };
  }

  test('a rebalancer drain shows who started it and warns before forcing', async function (assert) {
    this.client = client({
      accessorID: 'rebalancer',
      isRebalance: true,
      reason: 'fragmentation above threshold',
    });
    this.onForce = () => {};
    await render(
      hbs`<Clients::DrainDetails @client={{this.client}} @onForce={{this.onForce}} />`
    );
    assert.dom('[data-test-drain-started-by]').exists();
    assert.dom('[data-test-drain-origin-rebalancer]').exists();
    await click('[data-test-force] [data-test-idle-button]');
    assert.dom('[data-test-confirmation-message]').hasText(REBALANCE_MESSAGE);
    await componentA11yAudit(this.element, assert);
  });

  test('an operator drain keeps the old message', async function (assert) {
    this.client = client({ accessorID: 'ops-acc', isRebalance: false });
    this.onForce = () => {};
    await render(
      hbs`<Clients::DrainDetails @client={{this.client}} @onForce={{this.onForce}} />`
    );
    assert
      .dom('[data-test-drain-started-by]')
      .includesText('started by ops-acc');
    await click('[data-test-force] [data-test-idle-button]');
    assert
      .dom('[data-test-confirmation-message]')
      .hasText('Are you sure you want to force drain?');
  });
});
