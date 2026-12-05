/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import { module, test } from 'qunit';
import { setupRenderingTest } from 'ember-qunit';
import { render, click } from '@ember/test-helpers';
import { hbs } from 'ember-cli-htmlbars';
import Service from '@ember/service';
import { componentA11yAudit } from 'nomad-ui/tests/helpers/a11y-audit';

const WAITING = {
  waitingSince: new Date(Date.now() - 2 * 3600 * 1000),
  decision: '',
  decidedBy: '',
  decidedAt: null,
};

module('Integration | Component | deployments/gate', function (hooks) {
  setupRenderingTest(hooks);

  hooks.beforeEach(function () {
    const requests = (this.requests = []);
    this.answer = { status: 200, body: '{"Index":1}' };
    const test = this;
    this.owner.register(
      'service:token',
      class extends Service {
        aclEnabled = false;
        selfToken = null;
        selfTokenPolicies = [];
        async authorizedRawRequest(url, init) {
          requests.push({ url, ...init });
          return new window.Response(test.answer.body, {
            status: test.answer.status,
          });
        }
      }
    );
    this.changes = 0;
    this.onChange = () => this.changes++;
  });

  test('a waiting deployment shows how long it waits and both actions', async function (assert) {
    this.gate = WAITING;
    await render(hbs`<Deployments::Gate
      @deploymentId="d-1" @status="pending" @gate={{this.gate}}
      @namespace="prod" @jobName="web" @version={{4}} @region="" />`);

    assert
      .dom('[data-test-deployment-gate]')
      .hasAttribute('data-test-deployment-gate', 'waiting');
    assert
      .dom('[data-test-gate-waiting] [data-test-alert-title]')
      .hasText('Waiting for approval');
    assert
      .dom('[data-test-gate-waiting]')
      .includesText('Nothing of version 4 is placed');
    assert
      .dom('[data-test-gate-waiting-since]')
      .includesText('Waiting for 2 hours, since');
    assert.dom('[data-test-gate-approve]').hasText('Approve');
    assert.dom('[data-test-gate-reject]').hasText('Reject');
    assert.dom('[data-test-gate-not-permitted]').doesNotExist();
    await componentA11yAudit(this.element, assert);
  });

  test('approve runs the deployment and reports the change', async function (assert) {
    this.gate = WAITING;
    await render(hbs`<Deployments::Gate
      @deploymentId="d-1" @status="pending" @gate={{this.gate}}
      @jobName="web" @version={{4}} @region="eu" @onChange={{this.onChange}} />`);

    await click('[data-test-gate-approve]');
    assert.equal(this.requests.length, 1);
    assert.equal(this.requests[0].method, 'PUT');
    assert.equal(this.requests[0].url, '/v1/deployment/run/d-1?region=eu');
    assert.deepEqual(JSON.parse(this.requests[0].body), {
      DeploymentID: 'd-1',
    });
    assert.equal(this.changes, 1);
  });

  test('reject asks first, and only the confirmation fails the deployment', async function (assert) {
    this.gate = WAITING;
    await render(hbs`<Deployments::Gate
      @deploymentId="d-1" @status="pending" @gate={{this.gate}}
      @jobName="web" @version={{4}} @region="" @onChange={{this.onChange}} />`);

    await click('[data-test-gate-reject]');
    assert.dom('[data-test-confirm]').includesText('Reject version 4 of web?');
    assert
      .dom('[data-test-confirm-body]')
      .includesText('returns to the version that ran before');
    await click('[data-test-confirm-cancel]');
    assert.dom('[data-test-confirm]').doesNotExist();
    assert.equal(this.requests.length, 0, 'cancel sends nothing');

    await click('[data-test-gate-reject]');
    await click('[data-test-confirm-submit]');
    assert.equal(this.requests.length, 1);
    assert.equal(this.requests[0].method, 'PUT');
    assert.equal(this.requests[0].url, '/v1/deployment/fail/d-1');
    assert.dom('[data-test-confirm]').doesNotExist();
    assert.equal(this.changes, 1);
  });

  test('a failed rejection keeps the dialog open with the error', async function (assert) {
    this.gate = WAITING;
    this.answer = { status: 500, body: 'deployment d-1 is failed' };
    await render(hbs`<Deployments::Gate
      @deploymentId="d-1" @status="pending" @gate={{this.gate}}
      @jobName="web" @version={{4}} @region="" @onChange={{this.onChange}} />`);

    await click('[data-test-gate-reject]');
    await click('[data-test-confirm-submit]');
    assert.dom('[data-test-confirm-error]').hasText('deployment d-1 is failed');
    assert.dom('[data-test-gate-error]').doesNotExist();
    assert.equal(this.changes, 0);
  });

  test('a failed approval goes to @onError when given, else inline', async function (assert) {
    this.gate = WAITING;
    this.answer = { status: 403, body: 'Permission denied' };
    this.errors = [];
    this.onError = (e) => this.errors.push(e);
    await render(hbs`<Deployments::Gate
      @deploymentId="d-1" @status="pending" @gate={{this.gate}}
      @jobName="web" @version={{4}} @region="" @onError={{this.onError}} />`);
    await click('[data-test-gate-approve]');
    assert.deepEqual(this.errors, [
      {
        title: 'Could Not Approve Deployment',
        description:
          'Your ACL token does not grant permission to approve deployments.',
      },
    ]);
    assert.dom('[data-test-gate-error]').doesNotExist();

    await render(hbs`<Deployments::Gate
      @deploymentId="d-1" @status="pending" @gate={{this.gate}}
      @jobName="web" @version={{4}} @region="" />`);
    await click('[data-test-gate-approve]');
    assert
      .dom('[data-test-gate-error]')
      .hasText(
        'Your ACL token does not grant permission to approve deployments.'
      );
  });

  test('without submit-job in the namespace the actions are hidden', async function (assert) {
    const token = this.owner.lookup('service:token');
    token.aclEnabled = true;
    token.selfToken = { type: 'client' };
    token.selfTokenPolicies = [
      {
        rulesJSON: {
          Namespaces: [{ Name: 'prod', Capabilities: ['read-job'] }],
        },
      },
    ];
    this.gate = WAITING;
    await render(hbs`<Deployments::Gate
      @deploymentId="d-1" @status="pending" @gate={{this.gate}}
      @namespace="prod" @jobName="web" @version={{4}} @region="" />`);

    assert.dom('[data-test-gate-waiting]').exists();
    assert.dom('[data-test-gate-approve]').doesNotExist();
    assert.dom('[data-test-gate-reject]').doesNotExist();
    assert
      .dom('[data-test-gate-not-permitted]')
      .hasText('Approving or rejecting needs submit-job in namespace prod.');
  });

  test('a decided gate shows the decision, who and when', async function (assert) {
    const accessor = '3f2b6c1e-8d4a-4f0e-9b1c-2a7d5e6f8a90';
    this.gate = {
      waitingSince: new Date(2026, 11, 1, 9, 0, 0),
      decision: 'approved',
      decidedBy: accessor,
      decidedAt: new Date(2026, 11, 1, 10, 30, 0),
    };
    await render(hbs`<Deployments::Gate
      @deploymentId="d-1" @status="successful" @gate={{this.gate}}
      @jobName="web" @version={{4}} @region="" />`);

    assert.dom('[data-test-gate-approve]').doesNotExist();
    assert.dom('[data-test-gate-decision="approved"]').includesText('Approved');
    assert
      .dom('[data-test-gate-decision="approved"]')
      .includesText(`by token ${accessor}`);
    assert.dom('[data-test-gate-decided-by]').hasText(accessor);
    assert.dom('[data-test-gate-decided-at]').includesText('Dec 01');
    assert.dom('[data-test-gate-decided-at]').includesText('10:30:00');
    assert.dom('[data-test-gate-no-decider]').doesNotExist();
  });

  test('a decision by a workload identity shows the identity as given', async function (assert) {
    this.gate = {
      waitingSince: new Date(2026, 11, 1, 9, 0, 0),
      decision: 'rejected',
      decidedBy: 'alloc:5c1f0d2e-7a3b-4c8d-9e6f-0a1b2c3d4e5f',
      decidedAt: new Date(2026, 11, 1, 10, 30, 0),
    };
    await render(hbs`<Deployments::Gate
      @deploymentId="d-1" @status="failed" @gate={{this.gate}}
      @jobName="web" @version={{4}} @region="" />`);

    assert.dom('[data-test-gate-decision="rejected"]').includesText('Rejected');
    assert
      .dom('[data-test-gate-decision="rejected"]')
      .includesText('by alloc:5c1f0d2e-7a3b-4c8d-9e6f-0a1b2c3d4e5f');
    assert
      .dom('[data-test-gate-decision="rejected"]')
      .doesNotIncludeText('token');
    assert
      .dom('[data-test-gate-decided-by]')
      .hasText('alloc:5c1f0d2e-7a3b-4c8d-9e6f-0a1b2c3d4e5f');
    assert.dom('[data-test-gate-no-decider]').doesNotExist();
  });

  test('a decision without a recorded decider says only that', async function (assert) {
    this.gate = {
      waitingSince: new Date(2026, 11, 1, 9, 0, 0),
      decision: 'rejected',
      decidedBy: '',
      decidedAt: new Date(2026, 11, 1, 10, 30, 0),
    };
    await render(hbs`<Deployments::Gate
      @deploymentId="d-1" @status="failed" @gate={{this.gate}}
      @jobName="web" @version={{4}} @region="" />`);

    assert.dom('[data-test-gate-decided-by]').doesNotExist();
    assert
      .dom('[data-test-gate-no-decider]')
      .hasText('(no decider was recorded)');
    assert.dom('[data-test-gate-decision]').doesNotIncludeText('ACL');
  });

  test('@showDecision={{false}} hides the decision', async function (assert) {
    this.gate = { ...WAITING, decision: 'approved', decidedBy: 'acc-1' };
    await render(hbs`<Deployments::Gate
      @deploymentId="d-1" @status="running" @gate={{this.gate}}
      @jobName="web" @version={{4}} @region="" @showDecision={{false}} />`);
    assert.dom('[data-test-gate-decision]').doesNotExist();
    assert.dom('[data-test-gate-waiting]').doesNotExist();
  });
});
