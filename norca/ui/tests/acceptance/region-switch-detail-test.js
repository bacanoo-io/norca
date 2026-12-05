/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import {
  click,
  currentURL,
  resetOnerror,
  setupOnerror,
  visit,
  waitUntil,
} from '@ember/test-helpers';
import { Response } from 'miragejs';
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
    resetOnerror();
  });

  // The switch's transition is started by the switcher, so its rejection
  // reaches Ember.onerror (the error page or the abort handling is what
  // the tests look at): the expected error is let through, any other one
  // fails the test.
  function expectError(assert, matches) {
    setupOnerror((error) => {
      if (!matches(error)) {
        assert.ok(false, `unexpected error: ${error}`);
      }
    });
  }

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

  // A switch whose next page fails (an unreachable region) shows the
  // error page; the page left must not come back over the emptied store
  // when the user goes on from there.
  test('a failed switch, then a menu link: no crash, the target renders', async function (assert) {
    let unreachable = true;
    server.get(
      '/node/pools',
      function (schema, request) {
        if (unreachable && request.queryParams.region === 'region-2') {
          return new Response(500, {}, 'No path to region');
        }
        return this.serialize(schema.nodePools.all());
      },
      { timing: 300 }
    );

    await visit('/jobs/web@default');
    expectError(assert, (e) => String(e).includes('No path to region'));
    await Layout.navbar.regionSwitcher.select('region-2');
    assert.dom('[data-test-error]').exists('the error page');

    // Reachable again, but slow: the next page waits for its model, and
    // the page left must not show up over the emptied store meanwhile.
    unreachable = false;
    const going = click('[data-test-gutter-link="jobs"]');
    await waitUntil(
      () =>
        document.querySelector('[data-test-region-switching]') ||
        document.querySelector('[data-test-job-overview]') ||
        document.querySelector('[data-test-jobs-list]') ||
        !document.querySelector('[data-test-error]'),
      { timeout: 2000 }
    );
    assert
      .dom('[data-test-job-overview]')
      .doesNotExist('the page left is not drawn again meanwhile');
    await going;
    assert.dom('[data-test-error]').doesNotExist('the error page is gone');
    assert.ok(
      /^\/jobs\?.*region=region-2/.test(currentURL()),
      `the jobs list of region-2 (${currentURL()})`
    );
    assert.ok(JobsList.jobs.length > 0, 'the jobs list shows its jobs');
  });

  // An aborted request of the switch's next page: the app goes to the
  // switch target itself, without waiting for the user.
  test('an aborted switch lands on its target', async function (assert) {
    await visit('/jobs/web@default');
    const store = this.owner.lookup('service:store');
    const system = this.owner.lookup('service:system');
    const adapter = store.adapterFor('node-pool');
    const findAll = adapter.findAll;
    let aborts = 1;
    adapter.findAll = function () {
      if (aborts > 0 && system.activeRegion === 'region-2') {
        aborts--;
        return Promise.reject(new AbortError());
      }
      return findAll.apply(this, arguments);
    };

    expectError(assert, (e) => e instanceof AbortError);
    await Layout.navbar.regionSwitcher.select('region-2');
    assert.strictEqual(aborts, 0, 'the request was aborted');
    assert.ok(
      /^\/jobs\?.*region=region-2/.test(currentURL()),
      `the jobs list of region-2 (${currentURL()})`
    );
    assert.dom('[data-test-region-switching]').doesNotExist('switch done');
    assert.ok(JobsList.jobs.length > 0, 'the jobs list shows its jobs');
    adapter.findAll = findAll;
  });

  // Aborted again on the way to the target: the dashboard, and no loop.
  test('a switch aborted twice lands on the dashboard', async function (assert) {
    await visit('/jobs/web@default');
    const store = this.owner.lookup('service:store');
    const system = this.owner.lookup('service:system');
    const adapter = store.adapterFor('node-pool');
    const findAll = adapter.findAll;
    let aborts = 0;
    adapter.findAll = function () {
      if (system.activeRegion === 'region-2' && aborts < 2) {
        aborts++;
        return Promise.reject(new AbortError());
      }
      return findAll.apply(this, arguments);
    };

    expectError(assert, (e) => e instanceof AbortError);
    await Layout.navbar.regionSwitcher.select('region-2');
    assert.strictEqual(aborts, 2, 'aborted twice, then no more attempts');
    assert.ok(
      /^\/(\?|$)/.test(currentURL()),
      `the dashboard (${currentURL()})`
    );
    adapter.findAll = findAll;
  });
});
