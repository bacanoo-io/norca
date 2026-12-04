/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import { click, currentURL, visit } from '@ember/test-helpers';
import { module, test } from 'qunit';
import { setupApplicationTest } from 'ember-qunit';
import { setupMirage } from 'ember-cli-mirage/test-support';
import a11yAudit, { STRICT } from 'nomad-ui/tests/helpers/a11y-audit';
import { seedDeployments } from 'nomad-ui/mirage/norca/deployments';
import { useToken } from 'nomad-ui/tests/helpers/norca';

module('Acceptance | deployments', function (hooks) {
  setupApplicationTest(hooks);
  setupMirage(hooks);

  hooks.beforeEach(function () {
    window.localStorage.clear();
    server.create('agent');
    server.create('node-pool');
    server.create('node');
    ['eu-west', 'us-east', 'ap-south'].forEach((id) =>
      server.create('region', { id })
    );
    server.create('job', {
      id: 'api',
      createAllocations: false,
      noDeployments: true,
      shallow: true,
    });
    seedDeployments(server);
  });

  test('the list shows the deployments of the region in scope', async function (assert) {
    useToken(null, 'management');
    await visit('/deployments?region=eu-west');

    assert.dom('[data-test-page-title]').hasText('Deployments');
    assert.dom('[data-test-page-pretitle]').hasText('Workloads');
    assert
      .dom('[data-test-deployment-list] [data-test-ui-table-row]')
      .exists({ count: 1 });
    assert.dom('[data-test-deployment-list]').includesText('web');
    assert.dom('[data-test-deployment-list]').doesNotIncludeText('api');
    assert.dom('[data-test-rollout-card]').doesNotExist();
    await a11yAudit(assert, STRICT);
  });

  test('the list shows active deployments and, on request, the finished ones', async function (assert) {
    useToken(null, 'management');
    await visit('/deployments?region=eu-west');
    assert
      .dom('[data-test-deployment-list] [data-test-ui-table-row]')
      .exists({ count: 1 });
    await click('[data-test-show-all] input');
    assert
      .dom('[data-test-deployment-list] [data-test-ui-table-row]')
      .exists({ count: 2 });
    assert.dom('[data-test-deployment-list]').includesText('worker');
  });

  test('a deployment shows its groups, canaries and allocations', async function (assert) {
    useToken(null, 'management');
    await visit('/deployments/d-us-0000-0000-0000-000000000002?region=us-east');

    assert.dom('[data-test-page-title]').hasText('api v42');
    assert.dom('[data-test-deployment-status]').hasText('running');
    assert.dom('[data-test-group-canaries]').hasText('2 of 2');
    assert
      .dom('[data-test-deployment-allocations] [data-test-ui-table-row]')
      .exists({ count: 1 });
    assert.dom('[data-test-deployment-allocations]').includesText('canary');
    assert.dom('[data-test-deployment-rollout]').doesNotExist();
    await a11yAudit(assert, STRICT);
  });

  test('an unknown deployment says why it may be missing', async function (assert) {
    useToken(null, 'management');
    await visit('/deployments/nope?region=eu-west');
    assert
      .dom('[data-test-deployment-error]')
      .includesText('garbage collection');
    await click('[data-test-deployment-error] a');
    assert.ok(currentURL().startsWith('/deployments'));
  });
});
