/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import { currentURL, visit } from '@ember/test-helpers';
import { module, test } from 'qunit';
import { setupApplicationTest } from 'ember-qunit';
import { setupMirage } from 'ember-cli-mirage/test-support';
import { AbortError } from '@ember-data/adapter/error';
import a11yAudit from 'nomad-ui/tests/helpers/a11y-audit';
import JobsList from 'nomad-ui/tests/pages/jobs/list';
import Layout from 'nomad-ui/tests/pages/layout';

// A region switch empties the store. On a detail page the switch used to
// crash the render: the page was still drawn with its unloaded records
// while the next page loaded ("Cannot call filterBy before content is
// assigned" on the job page). The page is taken down before the store is
// emptied now, on every detail page.
module('Acceptance | region switch on detail pages', function (hooks) {
  setupApplicationTest(hooks);
  setupMirage(hooks);

  let job;
  let allocation;
  let deployment;
  let node;
  let volume;

  hooks.beforeEach(function () {
    window.localStorage.clear();
    server.create('agent');
    server.create('node-pool');
    node = server.create('node');
    server.create('region', { id: 'global' });
    server.create('region', { id: 'region-2' });
    job = server.create('job', {
      id: 'web',
      name: 'web',
      type: 'service',
      status: 'running',
      namespaceId: 'default',
      createAllocations: true,
    });
    allocation = server.db.allocations[0];
    deployment = server.create('deployment', { jobId: job.id });
    server.create('csi-plugin', { createVolumes: false });
    volume = server.create('csi-volume');
  });

  hooks.afterEach(function () {
    window.localStorage.clear();
  });

  async function switchFrom(assert, url) {
    await visit(url);
    assert.strictEqual(currentURL(), url, `on ${url}`);

    await Layout.navbar.regionSwitcher.select('region-2');
    assert.ok(
      currentURL().startsWith('/jobs?') &&
        currentURL().includes('region=region-2'),
      `the jobs list of region-2 follows (${currentURL()})`
    );
    assert.ok(JobsList.jobs.length > 0, 'the jobs list shows its jobs');
    assert.dom('[data-test-region-switching]').doesNotExist('switch done');
  }

  test('from a job page', async function (assert) {
    await switchFrom(assert, '/jobs/web@default');
    await a11yAudit(assert);
  });

  test('from an allocation page', async function (assert) {
    await switchFrom(assert, `/allocations/${allocation.id}`);
  });

  test('from a deployment page', async function (assert) {
    await switchFrom(assert, `/deployments/${deployment.id}`);
  });

  test('from a client page', async function (assert) {
    await switchFrom(assert, `/clients/${node.id}`);
  });

  test('from a volume page', async function (assert) {
    await switchFrom(assert, `/csi/volumes/${volume.id}@default`);
  });

  test('from a job page in region-2 back to the default region', async function (assert) {
    await visit('/jobs/web@default?region=region-2');
    await Layout.navbar.regionSwitcher.select('global');
    assert.strictEqual(currentURL(), '/jobs', 'the jobs list of global');
  });

  // A transition that fails does not reach routeDidChange: the error
  // action takes the spinner down, also for an aborted request.
  test('a failed switch does not leave the spinner up', async function (assert) {
    await visit('/jobs/web@default');
    const route = this.owner.lookup('route:application');
    const controller = this.owner.lookup('controller:application');
    controller.switchingRegion = true;
    route.actions.error.call(route, new AbortError());
    assert.false(controller.switchingRegion, 'cleared for an AbortError');

    controller.switchingRegion = true;
    route.actions.error.call(route, new Error('rpc error'));
    assert.false(controller.switchingRegion, 'cleared for another error');
    controller.set('error', null);
  });
});
