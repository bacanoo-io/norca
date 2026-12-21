/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import { module, test } from 'qunit';
import { setupRenderingTest } from 'ember-qunit';
import { render } from '@ember/test-helpers';
import { hbs } from 'ember-cli-htmlbars';
import { componentA11yAudit } from 'nomad-ui/tests/helpers/a11y-audit';

module('Integration | Component | jobs/placement', function (hooks) {
  setupRenderingTest(hooks);

  test('each group shows whether the rebalancer may drain a node that runs it', async function (assert) {
    const definition = {
      TaskGroups: [
        {
          Name: 'a',
          Migrate: { Rebalance: true, RebalanceScope: 'datacenter' },
        },
        { Name: 'b', Migrate: { Rebalance: true } },
        { Name: 'c', Migrate: { Rebalance: false } },
        { Name: 'd' },
      ],
    };
    this.job = {
      plainId: 'j',
      fetchRawDefinition: async () => definition,
    };
    await render(hbs`<Jobs::Placement @job={{this.job}} />`);
    const texts = [
      ...this.element.querySelectorAll('[data-test-rebalance]'),
    ].map((e) => e.textContent.trim());
    assert.deepEqual(texts, [
      'allowed (scope: datacenter)',
      'allowed',
      'not allowed',
      'not allowed',
    ]);
    assert
      .dom('[data-test-placement-group="a"]')
      .includesText(
        'Whether the rebalancer may drain a node that runs this group (migrate.rebalance).'
      );
    await componentA11yAudit(this.element, assert);
  });
});
