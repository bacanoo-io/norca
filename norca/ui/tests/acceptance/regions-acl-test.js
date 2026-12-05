/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import {
  click,
  currentURL,
  fillIn,
  triggerEvent,
  visit,
} from '@ember/test-helpers';
import { Response } from 'miragejs';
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
  async function openedWithRegion(assert, { runJob, gate }) {
    await visit('/jobs/web@default?region=region-2');
    assert.dom('[data-test-gate-waiting]').exists('the gate waits');
    assertActions(assert, gate, 'job page opened with ?region=region-2');
    await a11yAudit(assert);

    await JobsList.visit({ region: 'region-2' });
    assertRunJob(assert, runJob, 'jobs list in region-2');
  }

  // Switches in the region switcher on the job page, from the default
  // region and back. A switch on a job page goes to the jobs list, so the
  // gate is checked on the job page before each switch and after it.
  async function switchedRegions(assert, { runJob, gate }) {
    await JobsList.visit();
    assertRunJob(assert, runJob, 'jobs list in global');
    await visit('/jobs/web@default');
    assertActions(assert, gate, 'job page in global');

    await Layout.navbar.regionSwitcher.select('region-2');
    assertRunJob(assert, runJob, 'after the switch to region-2');
    await visit('/jobs/web@default?region=region-2');
    assert.dom('[data-test-gate-waiting]').exists('the gate waits');
    assertActions(assert, gate, 'after the switch to region-2');

    await Layout.navbar.regionSwitcher.select('global');
    assertRunJob(assert, runJob, 'after the switch back to global');
    await visit('/jobs/web@default');
    assertActions(assert, gate, 'after the switch back to global');
  }

  // The denying token may run jobs in another namespace (Run job counts
  // any namespace), not in default where the gated job is: on main its
  // case fails too, because there Run job is disabled after the switch.
  const TOKENS = [
    {
      name: 'a management token keeps every action',
      runJob: true,
      gate: true,
      use: () => useToken(null, 'management'),
    },
    {
      name: 'a token whose policy allows the actions keeps them',
      runJob: true,
      gate: true,
      use: () =>
        useToken({
          Namespaces: [
            { Name: 'default', Capabilities: ['read-job', 'submit-job'] },
          ],
        }),
    },
    {
      name: 'a token whose policy denies the gate keeps only what it allows',
      runJob: true,
      gate: false,
      use: () =>
        useToken({
          Namespaces: [
            { Name: 'default', Capabilities: ['read-job'] },
            { Name: 'prod', Capabilities: ['read-job', 'submit-job'] },
          ],
        }),
    },
  ];

  for (const { name, runJob, gate, use } of TOKENS) {
    test(`${name} on a page opened with ?region=`, async function (assert) {
      use();
      await openedWithRegion(assert, { runJob, gate });
    });

    test(`${name} across region switches`, async function (assert) {
      use();
      await switchedRegions(assert, { runJob, gate });
    });
  }

  // I1: a token local to the region left does not exist in the new one.
  // The answer of the new region drops it and the sign-in page follows.
  test('a token local to the region left is dropped in the new region', async function (assert) {
    useToken(null, 'management');
    server.get('/acl/token/self', function (schema, request) {
      if (request.queryParams.region === 'region-2') {
        return new Response(404, {}, 'ACL token not found');
      }
      const token = schema.tokens.findBy({
        secretId: request.requestHeaders['X-Nomad-Token'],
      });
      return this.serialize(token);
    });

    await JobsList.visit();
    assertRunJob(assert, true, 'jobs list in global');
    await visit('/jobs/web@default');

    await Layout.navbar.regionSwitcher.select('region-2');
    assert.ok(
      currentURL().startsWith('/login'),
      `the sign-in page follows (${currentURL()})`
    );
    const token = this.owner.lookup('service:token');
    assert.notOk(token.selfToken, 'no token');
    assert.true(token.tokenNotFound, 'the token was not found');
  });

  // I2: what changed meanwhile in the other tab applies after the switch:
  // a deleted policy is gone, an edited one has its new rules.
  test('policies deleted or edited meanwhile are fetched again after a switch', async function (assert) {
    const token = useToken({
      Namespaces: [{ Name: 'default', Capabilities: ['read-job'] }],
    });
    const extra = server.create('policy', {
      id: 'extra',
      name: 'extra',
      rulesJSON: {
        Namespaces: [{ Name: 'prod', Capabilities: ['submit-job'] }],
      },
    });
    token.policyIds = [...token.policyIds, 'extra'];
    token.save();
    const own = server.schema.policies.find(token.policyIds[0]);

    await JobsList.visit();
    assertRunJob(assert, true, 'jobs list in global (extra grants submit-job)');
    await visit('/jobs/web@default');
    assertActions(assert, false, 'job page in global');

    // Meanwhile: "extra" is deleted, the own policy gains submit-job.
    extra.destroy();
    own.update({
      rulesJSON: {
        Namespaces: [
          { Name: 'default', Capabilities: ['read-job', 'submit-job'] },
        ],
      },
    });

    await Layout.navbar.regionSwitcher.select('region-2');
    const store = this.owner.lookup('service:store');
    assert.notOk(
      store.peekRecord('policy', 'extra'),
      'the deleted policy is not in the store'
    );
    await visit('/jobs/web@default?region=region-2');
    assertActions(assert, true, 'the edited policy applies');
  });

  // A failed fetch in the new region keeps the records held: the actions
  // neither blink nor disappear.
  test('a failed fetch of the token after a switch keeps the actions', async function (assert) {
    useToken(null, 'management');
    server.get('/acl/token/self', function (schema, request) {
      if (request.queryParams.region === 'region-2') {
        return new Response(500, {}, 'rpc error: no path to region');
      }
      const token = schema.tokens.findBy({
        secretId: request.requestHeaders['X-Nomad-Token'],
      });
      return this.serialize(token);
    });

    await visit('/jobs/web@default');
    await Layout.navbar.regionSwitcher.select('region-2');
    assertRunJob(assert, true, 'after the switch to region-2');
    await visit('/jobs/web@default?region=region-2');
    assertActions(assert, true, 'job page in region-2');
    assert.ok(
      server.pretender.handledRequests.some(
        (r) => r.url === '/v1/acl/token/self?region=region-2'
      ),
      'the token was fetched from region-2'
    );
  });

  // The kept records do not outlive the token: sign out after a switch,
  // sign in with a read-only token, and its own policies apply.
  test('after a switch, the next token does not inherit the kept records', async function (assert) {
    useToken(null, 'management');
    const readOnly = server.create('token', { type: 'client' });
    const policy = server.create('policy', {
      id: 'read-only',
      name: 'read-only',
      rulesJSON: {
        Namespaces: [{ Name: 'default', Capabilities: ['read-job'] }],
      },
    });
    readOnly.policyIds = [policy.id];
    readOnly.save();
    // A request without a token gets "not found", as from a cluster with
    // ACLs (Mirage's default answers it as a cluster without ACLs).
    server.get('/acl/token/self', function (schema, request) {
      const secret = request.requestHeaders['X-Nomad-Token'];
      const token = secret && schema.tokens.findBy({ secretId: secret });
      if (!token) return new Response(404, {}, 'ACL token not found');
      return this.serialize(token);
    });

    await visit('/jobs/web@default');
    await Layout.navbar.regionSwitcher.select('region-2');
    assertRunJob(assert, true, 'management token after the switch');

    // Sign out on the profile page and sign in with the read-only token.
    await visit('/settings/tokens?region=region-2');
    await click('[data-test-token-clear]');
    assert.ok(
      currentURL().startsWith('/login'),
      `signed out (${currentURL()})`
    );
    await fillIn(
      '[data-test-login-token] [data-test-token-secret]',
      readOnly.secretId
    );
    await triggerEvent('[data-test-login-token] form', 'submit');
    const token = this.owner.lookup('service:token');
    assert.strictEqual(token.restoredSelfToken, undefined, 'nothing kept');
    assert.strictEqual(token.restoredPolicies, undefined, 'nothing kept');

    await JobsList.visit({ region: 'region-2' });
    assertRunJob(assert, false, 'read-only token');
    await visit('/jobs/web@default?region=region-2');
    assertActions(assert, false, 'read-only token');
    assert.strictEqual(token.selfToken.accessor, readOnly.id);
  });
});
