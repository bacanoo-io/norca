/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import { visit } from '@ember/test-helpers';
import { module, test } from 'qunit';
import { setupApplicationTest } from 'ember-qunit';
import { setupMirage } from 'ember-cli-mirage/test-support';
import a11yAudit from 'nomad-ui/tests/helpers/a11y-audit';
import JobsList from 'nomad-ui/tests/pages/jobs/list';
import Layout from 'nomad-ui/tests/pages/layout';
import { useToken } from 'nomad-ui/tests/helpers/norca';

// The ACL objects (the token, its policies and roles) are global: a region
// switch, or a page opened with ?region= of another region, must keep what
// the token may do. The capability-gated actions stay as the token's
// policies say: the Run job button (an ember-can ability) and the approval
// gate's Approve and Reject (utils/norca-acl).
module('Acceptance | regions with ACLs', function (hooks) {
  setupApplicationTest(hooks);
  setupMirage(hooks);

  hooks.beforeEach(function () {
    window.localStorage.clear();
    server.create('agent');
    server.create('node-pool');
    server.create('node');
    server.create('region', { id: 'global' });
    server.create('region', { id: 'region-2' });
    const job = server.create('job', 'withGate', {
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
    server.create('deployment', 'waitingForApproval', {
      jobId: job.id,
      versionNumber: 3,
    });
  });

  hooks.afterEach(function () {
    window.localStorage.clear();
  });

  function assertActions(assert, allowed, where) {
    if (allowed) {
      assert.dom('[data-test-gate-approve]').exists(`${where}: Approve shown`);
      assert.dom('[data-test-gate-reject]').exists(`${where}: Reject shown`);
    } else {
      assert
        .dom('[data-test-gate-approve]')
        .doesNotExist(`${where}: Approve hidden`);
      assert
        .dom('[data-test-gate-reject]')
        .doesNotExist(`${where}: Reject hidden`);
    }
  }

  function assertRunJob(assert, allowed, where) {
    assert.equal(
      !!JobsList.runJobButton.isDisabled,
      !allowed,
      `${where}: Run job ${allowed ? 'enabled' : 'disabled'}`
    );
  }

  // A page opened directly with ?region= of another region.
  async function openedWithRegion(assert, allowed) {
    await visit('/jobs/web@default?region=region-2');
    assert.dom('[data-test-gate-waiting]').exists('the gate waits');
    assertActions(assert, allowed, 'job page opened with ?region=region-2');
    await a11yAudit(assert);

    await JobsList.visit({ region: 'region-2' });
    assertRunJob(assert, allowed, 'jobs list in region-2');
  }

  // Switches in the region switcher, from the default region and back.
  async function switchedRegions(assert, allowed) {
    await JobsList.visit();
    assertRunJob(assert, allowed, 'jobs list in global');

    await Layout.navbar.regionSwitcher.select('region-2');
    assertRunJob(assert, allowed, 'after the switch to region-2');
    await visit('/jobs/web@default?region=region-2');
    assert.dom('[data-test-gate-waiting]').exists('the gate waits');
    assertActions(assert, allowed, 'after the switch to region-2');

    await JobsList.visit({ region: 'region-2' });
    await Layout.navbar.regionSwitcher.select('global');
    assertRunJob(assert, allowed, 'after the switch back to global');
    await visit('/jobs/web@default');
    assertActions(assert, allowed, 'after the switch back to global');
  }

  const TOKENS = [
    {
      name: 'a management token keeps every action',
      allowed: true,
      use: () => useToken(null, 'management'),
    },
    {
      name: 'a token whose policy allows the actions keeps them',
      allowed: true,
      use: () =>
        useToken({
          Namespaces: [
            { Name: 'default', Capabilities: ['read-job', 'submit-job'] },
          ],
        }),
    },
    {
      name: 'a token whose policy does not allow the actions does not get them',
      allowed: false,
      use: () =>
        useToken({
          Namespaces: [{ Name: 'default', Capabilities: ['read-job'] }],
        }),
    },
  ];

  for (const { name, allowed, use } of TOKENS) {
    test(`${name} on a page opened with ?region=`, async function (assert) {
      use();
      await openedWithRegion(assert, allowed);
    });

    test(`${name} across region switches`, async function (assert) {
      use();
      await switchedRegions(assert, allowed);
    });
  }
});
