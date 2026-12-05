/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import { click, visit } from '@ember/test-helpers';
import { module, test } from 'qunit';
import { setupApplicationTest } from 'ember-qunit';
import { setupMirage } from 'ember-cli-mirage/test-support';
import { Response } from 'miragejs';
import a11yAudit, { STRICT } from 'nomad-ui/tests/helpers/a11y-audit';
import { useToken, lastRequest, lastBody } from 'nomad-ui/tests/helpers/norca';

// The approval gate on the job page: the overview and the Deployments tab
// of a job with gate { approval = true } whose latest deployment waits.
module('Acceptance | job approval gate', function (hooks) {
  setupApplicationTest(hooks);
  setupMirage(hooks);

  let job;
  let deployment;

  hooks.beforeEach(function () {
    window.localStorage.clear();
    server.create('node-pool');
    server.create('node');
    job = server.create('job', 'withGate', {
      id: 'web',
      name: 'web',
      type: 'service',
      status: 'running',
      namespaceId: 'default',
      version: 3,
      createAllocations: false,
      noDeployments: true,
      shallow: true,
    });
    deployment = server.create('deployment', 'waitingForApproval', {
      jobId: job.id,
      versionNumber: 3,
    });
  });

  test('the overview says that the latest deployment waits for approval', async function (assert) {
    useToken(null, 'management');
    await visit('/jobs/web@default');

    assert.dom('[data-test-job-gate]').hasText('Approval gate');
    assert
      .dom('[data-test-job-stat="gate"]')
      .includesText('On (this version is gated)');
    assert
      .dom('[data-test-gate-waiting] [data-test-alert-title]')
      .hasText('Waiting for approval');
    assert
      .dom('[data-test-gate-waiting-since]')
      .includesText('Waiting for 25 minutes, since');
    assert
      .dom('[data-test-latest-deployment-status]')
      .hasText('waiting for approval');
    await a11yAudit(assert, STRICT);
  });

  test('approve on the overview opens the gate and the deployment runs', async function (assert) {
    useToken(null, 'management');
    await visit('/jobs/web@default');

    await click('[data-test-gate-approve]');
    assert.ok(lastRequest('PUT', `/v1/deployment/run/${deployment.id}`));
    assert.deepEqual(lastBody('PUT', '/v1/deployment/run/'), {
      DeploymentID: deployment.id,
    });
    assert.equal(server.db.deployments.find(deployment.id).status, 'running');
    assert.equal(
      server.db.deployments.find(deployment.id).gate.Decision,
      'approved'
    );

    assert.dom('[data-test-gate-waiting]').doesNotExist();
    assert
      .dom('[data-test-job-status-badge]')
      .includesText(`Deploying ${deployment.id.split('-')[0]}`);
  });

  test('a refused approval shows the error like the other deployment actions', async function (assert) {
    useToken(null, 'management');
    server.put(
      '/deployment/run/:id',
      () => new Response(500, {}, 'rpc error: deployment is not pending')
    );
    await visit('/jobs/web@default');

    await click('[data-test-gate-approve]');
    assert
      .dom('[data-test-job-overview] [data-test-job-error-title]')
      .hasText('Could Not Approve Deployment');
    assert
      .dom('[data-test-job-overview] [data-test-job-error-body]')
      .hasText('rpc error: deployment is not pending');
    assert.dom('[data-test-gate-waiting]').exists();
  });

  test('reject on the Deployments tab asks first and records the rejection', async function (assert) {
    useToken(null, 'management');
    await visit('/jobs/web@default/deployments');

    assert
      .dom('[data-test-deployment] [data-test-deployment-status]')
      .hasText('waiting for approval');

    await click('[data-test-deployment] [data-test-gate-reject]');
    assert.dom('[data-test-confirm]').includesText('Reject version 3 of web?');
    await click('[data-test-confirm-cancel]');
    assert.notOk(lastRequest('PUT', '/v1/deployment/fail/'), 'nothing sent');

    await click('[data-test-deployment] [data-test-gate-reject]');
    await click('[data-test-confirm-submit]');
    assert.ok(lastRequest('PUT', `/v1/deployment/fail/${deployment.id}`));
    assert.equal(server.db.deployments.find(deployment.id).status, 'failed');

    assert
      .dom('[data-test-deployment] [data-test-deployment-status]')
      .hasText('failed');
    assert
      .dom('[data-test-deployment] [data-test-gate-decision="rejected"]')
      .includesText('Rejected');
  });

  test('without submit-job the approve and reject buttons are hidden', async function (assert) {
    useToken({
      Namespaces: [{ Name: 'default', Capabilities: ['read-job'] }],
    });
    await visit('/jobs/web@default');

    assert.dom('[data-test-gate-waiting]').exists();
    assert.dom('[data-test-gate-approve]').doesNotExist();
    assert.dom('[data-test-gate-reject]').doesNotExist();
    assert
      .dom('[data-test-gate-not-permitted]')
      .includesText('submit-job in namespace default');

    await visit('/jobs/web@default/deployments');
    assert.dom('[data-test-gate-waiting]').exists();
    assert.dom('[data-test-gate-approve]').doesNotExist();
  });

  test('a job without a gate shows neither the badge nor the gate', async function (assert) {
    useToken(null, 'management');
    server.create('job', {
      id: 'plain',
      name: 'plain',
      type: 'service',
      namespaceId: 'default',
      createAllocations: false,
      shallow: true,
    });
    await visit('/jobs/plain@default');

    assert.dom('[data-test-job-gate]').doesNotExist();
    assert.dom('[data-test-job-stat="gate"]').doesNotExist();
    assert.dom('[data-test-deployment-gate]').doesNotExist();
  });
});
