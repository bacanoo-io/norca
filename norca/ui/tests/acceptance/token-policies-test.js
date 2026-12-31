/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import {
  currentURL,
  fillIn,
  settled,
  triggerEvent,
  visit,
} from '@ember/test-helpers';
import { Response } from 'miragejs';
import { module, test } from 'qunit';
import { setupApplicationTest } from 'ember-qunit';
import { setupMirage } from 'ember-cli-mirage/test-support';
import a11yAudit from 'nomad-ui/tests/helpers/a11y-audit';
import { useToken } from 'nomad-ui/tests/helpers/norca';

// The policies of the token decide the capability-gated actions, here the
// approval gate's Approve and Reject (utils/norca-acl). The server keeps
// the name of a deleted policy on the token and answers 404 for it: the
// grants of the deleted policy go, the others stay.
module('Acceptance | token policies', function (hooks) {
  setupApplicationTest(hooks);
  setupMirage(hooks);

  hooks.beforeEach(function () {
    window.localStorage.clear();
    server.create('agent');
    server.create('node-pool');
    server.create('node');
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
    window.sessionStorage.removeItem('norcaLoginRedirect');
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

  // Deleted as by DELETE /v1/acl/policy/:id in Mirage (see mirage/config).
  function deletePolicy(id) {
    server.db.policies.update(id, { deleted: true });
  }

  function tokenWithDeletedPolicy() {
    const token = useToken({
      Namespaces: [
        { Name: 'default', Capabilities: ['read-job', 'submit-job'] },
      ],
    });
    const gone = server.create('policy', {
      id: 'gone',
      name: 'gone',
      rulesJSON: {
        Namespaces: [{ Name: 'prod', Capabilities: ['submit-job'] }],
      },
    });
    token.policyIds = [...token.policyIds, gone.id];
    token.save();
    return { token, gone };
  }

  test('a token naming a deleted policy keeps its other grants on a full load', async function (assert) {
    tokenWithDeletedPolicy();
    deletePolicy('gone');

    await visit('/jobs/web@default');
    assert.dom('[data-test-gate-waiting]').exists('the gate waits');
    assertActions(assert, true, 'the other policy allows the gate');
    await a11yAudit(assert);
    const token = this.owner.lookup('service:token');
    assert.deepEqual(
      token.selfTokenPolicies.map((p) => p.name),
      [token.selfToken.hasMany('policies').ids()[0]],
      'only the existing policy is held'
    );
  });

  test('a token naming a deleted policy keeps its other grants after a sign-in', async function (assert) {
    const { token } = tokenWithDeletedPolicy();
    deletePolicy('gone');
    window.localStorage.removeItem('nomadTokenSecret');
    server.get('/acl/token/self', function (schema, request) {
      const secret = request.requestHeaders['X-Nomad-Token'];
      const found = secret && schema.tokens.findBy({ secretId: secret });
      if (!found) return new Response(404, {}, 'ACL token not found');
      return this.serialize(found);
    });

    await visit('/login');
    assert.ok(currentURL().startsWith('/login'), 'the sign-in page');
    await fillIn(
      '[data-test-login-token] [data-test-token-secret]',
      token.secretId
    );
    await triggerEvent('[data-test-login-token] form', 'submit');

    await visit('/jobs/web@default');
    assertActions(assert, true, 'the other policy allows the gate');
  });

  // A tab that loads again after a sign-out, and then after a sign-in, in
  // another tab: each load is an app of its own, so the parts are two tests.
  test('a tab without a token remembers its page', async function (assert) {
    server.create('token');
    server.get(
      '/acl/token/self',
      () => new Response(404, {}, 'ACL token not found')
    );
    // The way to the sign-in page ends the first transition, and visit()
    // reports that.
    try {
      await visit('/jobs/web@default');
    } catch (e) {
      if (e.message !== 'TransitionAborted') throw e;
    }
    await settled();
    assert.ok(currentURL().startsWith('/login'), currentURL());
    assert.strictEqual(
      this.owner.lookup('service:token').loginRedirect,
      '/jobs/web@default'
    );
  });

  test('a tab at the sign-in page comes back to its page when there is a token', async function (assert) {
    useToken(null, 'management');
    window.sessionStorage.setItem('norcaLoginRedirect', '/jobs/web@default');
    await visit('/login');
    assert.strictEqual(currentURL(), '/jobs/web@default');

    await visit('/login');
    assert.strictEqual(currentURL(), '/', 'only once');
  });

  test('a policy named by the token and by its role is fetched once', async function (assert) {
    const token = useToken({
      Namespaces: [
        { Name: 'default', Capabilities: ['read-job', 'submit-job'] },
      ],
    });
    const shared = token.policyIds[0];
    const role = server.create('role', {
      id: 'deployer',
      name: 'deployer',
      policyIds: [shared],
    });
    token.roleIds = [role.id];
    token.save();

    await visit('/jobs/web@default');
    assertActions(assert, true, 'the shared policy allows the gate');
    const gets = server.pretender.handledRequests.filter(
      (r) => r.method === 'GET' && r.url.startsWith(`/v1/acl/policy/${shared}`)
    );
    assert.strictEqual(gets.length, 1, 'one request for the shared policy');
  });
});
