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
import { Response } from 'miragejs';
import {
  seedDeployments,
  SEED_APPROVER,
} from 'nomad-ui/mirage/norca/deployments';
import { useToken, lastRequest, lastBody } from 'nomad-ui/tests/helpers/norca';

const WAITING = 'd-bl-0000-0000-0000-000000000008';
const APPROVED = 'd-bl-0000-0000-0000-000000000007';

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
      .exists({ count: 2 });
    assert.dom('[data-test-deployment-list]').includesText('web');
    assert.dom('[data-test-deployment-list]').includesText('billing');
    assert.dom('[data-test-deployment-list]').doesNotIncludeText('api');
    assert.dom('[data-test-rollout-card]').doesNotExist();
    await a11yAudit(assert, STRICT);
  });

  test('the list shows active deployments and, on request, the finished ones', async function (assert) {
    useToken(null, 'management');
    await visit('/deployments?region=eu-west');
    assert
      .dom('[data-test-deployment-list] [data-test-ui-table-row]')
      .exists({ count: 2 });
    await click('[data-test-show-all] input');
    assert
      .dom('[data-test-deployment-list] [data-test-ui-table-row]')
      .exists({ count: 4 });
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
  test('a deployment that waits for approval says so in the list', async function (assert) {
    useToken(null, 'management');
    await visit('/deployments?region=eu-west');

    assert
      .dom(
        `[data-test-deployment-row="${WAITING}"] [data-test-deployment-status]`
      )
      .hasText('waiting for approval');
    assert
      .dom(`[data-test-deployment-row="${WAITING}"]`)
      .includesText('Deployment is waiting for approval');
  });

  test('a waiting deployment shows since when it waits, and approve opens the gate', async function (assert) {
    const token = useToken(null, 'management');
    await visit(`/deployments/${WAITING}?region=eu-west`);

    assert.dom('[data-test-page-title]').hasText('billing v8');
    assert.dom('[data-test-deployment-status]').hasText('waiting for approval');
    assert
      .dom('[data-test-gate-waiting] [data-test-alert-title]')
      .hasText('Waiting for approval');
    assert
      .dom('[data-test-gate-waiting-since]')
      .includesText('Waiting for 2 hours, since');
    await a11yAudit(assert, STRICT);

    await click('[data-test-gate-approve]');
    const request = lastRequest('PUT', `/v1/deployment/run/${WAITING}`);
    assert.ok(request, 'PUT /v1/deployment/run/<id>');
    assert.ok(request.url.includes('region=eu-west'));
    assert.deepEqual(lastBody('PUT', '/v1/deployment/run/'), {
      DeploymentID: WAITING,
    });

    assert.dom('[data-test-deployment-status]').hasText('running');
    assert.dom('[data-test-gate-waiting]').doesNotExist();
    assert.dom('[data-test-gate-decision="approved"]').includesText('Approved');
    assert.dom('[data-test-gate-decided-by]').hasText(token.accessorId);
    assert.dom('[data-test-gate-decided-at]').exists();
  });

  test('reject asks for a confirmation and records the rejection', async function (assert) {
    useToken(null, 'management');
    await visit(`/deployments/${WAITING}?region=eu-west`);

    await click('[data-test-gate-reject]');
    assert
      .dom('[data-test-confirm]')
      .includesText('Reject version 8 of billing?');
    await click('[data-test-confirm-cancel]');
    assert.notOk(lastRequest('PUT', '/v1/deployment/fail/'), 'nothing sent');
    assert.dom('[data-test-deployment-status]').hasText('waiting for approval');

    await click('[data-test-gate-reject]');
    await click('[data-test-confirm-submit]');
    assert.ok(lastRequest('PUT', `/v1/deployment/fail/${WAITING}`));
    assert.dom('[data-test-confirm]').doesNotExist();
    assert.dom('[data-test-deployment-status]').hasText('failed');
    assert
      .dom('[data-test-deployment-description]')
      .hasText('Deployment rejected');
    assert.dom('[data-test-gate-decision="rejected"]').includesText('Rejected');
  });

  test('approving and rejecting need submit-job in the namespace', async function (assert) {
    useToken({
      Namespaces: [{ Name: 'default', Capabilities: ['read-job'] }],
    });
    await visit(`/deployments/${WAITING}?region=eu-west`);

    assert.dom('[data-test-gate-waiting]').exists();
    assert.dom('[data-test-gate-approve]').doesNotExist();
    assert.dom('[data-test-gate-reject]').doesNotExist();
    assert
      .dom('[data-test-gate-not-permitted]')
      .includesText('submit-job in namespace default');
  });

  test('a token with submit-job in the namespace may decide', async function (assert) {
    useToken({
      Namespaces: [
        { Name: 'default', Capabilities: ['read-job', 'submit-job'] },
      ],
    });
    await visit(`/deployments/${WAITING}?region=eu-west`);

    assert.dom('[data-test-gate-approve]').exists();
    assert.dom('[data-test-gate-reject]').exists();
    assert.dom('[data-test-gate-not-permitted]').doesNotExist();
  });

  test('a refused approval shows the error', async function (assert) {
    useToken(null, 'management');
    server.put(
      '/deployment/run/:id',
      () => new Response(403, {}, 'Permission denied')
    );
    await visit(`/deployments/${WAITING}?region=eu-west`);

    await click('[data-test-gate-approve]');
    assert
      .dom('[data-test-gate-error]')
      .hasText(
        'Your ACL token does not grant permission to approve deployments.'
      );
    assert.dom('[data-test-deployment-status]').hasText('waiting for approval');
  });

  test('a decided deployment shows the decision, who and when', async function (assert) {
    useToken(null, 'management');
    await visit(`/deployments/${APPROVED}?region=eu-west`);

    assert.dom('[data-test-deployment-status]').hasText('successful');
    assert.dom('[data-test-gate-waiting]').doesNotExist();
    assert.dom('[data-test-gate-approve]').doesNotExist();
    assert.dom('[data-test-gate-decision="approved"]').includesText('Approved');
    assert.dom('[data-test-gate-decided-by]').hasText(SEED_APPROVER);
    assert
      .dom('[data-test-gate-decision]')
      .includesText(`by token ${SEED_APPROVER}`);
    assert.dom('[data-test-gate-decided-at]').exists();
  });

  test('a deployment without a gate shows no gate', async function (assert) {
    useToken(null, 'management');
    await visit('/deployments/d-us-0000-0000-0000-000000000002?region=us-east');
    assert.dom('[data-test-deployment-gate]').doesNotExist();
  });
});
