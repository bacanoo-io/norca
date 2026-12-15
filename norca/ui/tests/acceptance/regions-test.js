/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import { click, currentURL, fillIn, find, visit } from '@ember/test-helpers';
import { Response } from 'miragejs';
import { module, test } from 'qunit';
import { setupApplicationTest } from 'ember-qunit';
import { setupMirage } from 'ember-cli-mirage/test-support';
import a11yAudit from 'nomad-ui/tests/helpers/a11y-audit';
import JobsList from 'nomad-ui/tests/pages/jobs/list';
import ClientsList from 'nomad-ui/tests/pages/clients/list';
import Layout from 'nomad-ui/tests/pages/layout';
import Tokens from 'nomad-ui/tests/pages/settings/tokens';
import { lastBody } from 'nomad-ui/tests/helpers/norca';

// Every region is its own cluster. The UI talks to the region of its agent
// only; ui.region_urls of the agent configuration lists the web UIs of the
// other regions, and the region switcher links to them.
function agentConfig(regionURLs) {
  return {
    Region: 'eu-1',
    UI: { Enabled: true, ...(regionURLs ? { RegionURLs: regionURLs } : {}) },
    ACL: { Enabled: true },
    Version: { Version: '1.1.0', VersionMetadata: '', VersionPrerelease: '' },
  };
}

// The agent configuration needs agent:read; the tokens here hold none but
// the management token.
function agentSelfNeedsManagement(managementSecret) {
  server.get('/agent/self', function ({ agents }, req) {
    if (req.requestHeaders['X-Nomad-Token'] !== managementSecret) {
      return new Response(403, {}, 'Permission denied');
    }
    return agents.first();
  });
}

// A client token with quota write and nothing else.
function quotaWriter() {
  const token = server.create('token', { type: 'client' });
  const policy = server.create('policy', {
    id: 'quota-writer',
    name: 'quota-writer',
    rulesJSON: { Quota: { Policy: 'write' } },
  });
  token.policyIds = [policy.id];
  token.save();
  return token;
}

module('Acceptance | regions', function (hooks) {
  setupApplicationTest(hooks);
  setupMirage(hooks);

  hooks.beforeEach(function () {
    window.localStorage.clear();
    server.create('node-pool');
    server.create('node');
    server.createList('job', 2, {
      createAllocations: false,
      noDeployments: true,
    });
  });

  test('without region URLs there is no region switcher', async function (assert) {
    server.create('agent', { config: agentConfig() });

    await JobsList.visit();

    assert.notOk(Layout.navbar.regionSwitcher.isPresent, 'no region switcher');
    assert.ok(document.title.includes('Jobs'));
    assert.ok(
      document.title.includes('eu-1'),
      'the own region is in the title'
    );
  });

  test('the region switcher links to the UIs of the other regions, in the same tab', async function (assert) {
    server.create('agent', {
      config: agentConfig({
        'us-1': 'https://us-1.example.com/ui',
        'eu-1': 'https://eu-1.example.com/ui',
        'ap-1': 'http://ap-1.example.com:4646/ui',
        bad: 'javascript:alert(1)',
      }),
    });

    await JobsList.visit();
    await a11yAudit(assert);

    const switcher = Layout.navbar.regionSwitcher;
    assert.ok(switcher.isPresent, 'the region switcher is shown');
    assert.strictEqual(switcher.label, 'eu-1', 'it names the own region');
    await switcher.open();
    assert.deepEqual(
      switcher.links.map((l) => l.region),
      ['ap-1', 'us-1'],
      'the other regions with an http(s) URL, sorted; the own region is left out'
    );
    assert.strictEqual(
      switcher.links.objectAt(0).href,
      'http://ap-1.example.com:4646/ui'
    );
    assert.strictEqual(
      switcher.links.objectAt(1).href,
      'https://us-1.example.com/ui'
    );
    switcher.links.forEach((link) => {
      assert.notOk(link.target, `${link.region} opens in the same tab`);
    });
    assert.ok(document.title.includes('eu-1'), 'the region is in the title');
  });

  test('pages and api requests never name a region', async function (assert) {
    server.create('agent', {
      config: agentConfig({ 'us-1': 'https://us-1.example.com/ui' }),
    });

    await JobsList.visit();
    assert.strictEqual(currentURL(), '/jobs', 'no region query param');
    const jobId = JobsList.jobs.objectAt(0).id;
    await JobsList.jobs.objectAt(0).clickRow();
    assert.strictEqual(currentURL(), `/jobs/${jobId}@default`);
    await ClientsList.visit();
    assert.strictEqual(currentURL(), '/clients');
    await Layout.gutter.visitServers();
    await visit('/');

    server.pretender.handledRequests.forEach((req) => {
      assert.notOk(req.url.includes('region='), req.url);
    });
  });

  test('a token without agent:read signs in: the title and the quota form name the own region', async function (assert) {
    server.create('agent', { config: agentConfig() });
    server.create('region', { id: 'eu-1' });
    const management = server.create('token', { type: 'management' });
    agentSelfNeedsManagement(management.secretId);
    const token = quotaWriter();

    await Tokens.visit();
    await Tokens.secret(token.secretId).submit();
    await visit('/quotas/new');

    assert.ok(
      document.title.includes('eu-1'),
      'the own region is in the title'
    );
    const select = find('[data-test-limit-region]');
    assert.deepEqual(
      [...select.options].map((o) => o.value),
      ['eu-1'],
      'the form offers the own region only'
    );
    await fillIn('[data-test-quota-name]', 'team-c');
    await fillIn('[data-test-limit-input="cpu"]', '1000');
    await click('[data-test-quota-save]');
    const body = lastBody('PUT', '/v1/quota/team-c');
    assert.strictEqual(body.Limits[0].Region, 'eu-1', 'the limit is of eu-1');
  });

  test('the region switcher appears after a sign-in, without a reload', async function (assert) {
    server.create('agent', {
      config: agentConfig({ 'us-1': 'https://us-1.example.com/ui' }),
    });
    server.create('region', { id: 'eu-1' });
    const management = server.create('token', { type: 'management' });
    agentSelfNeedsManagement(management.secretId);

    await Tokens.visit();
    assert.notOk(
      Layout.navbar.regionSwitcher.isPresent,
      'no switcher before the sign-in: the agent configuration is not readable'
    );

    await Tokens.secret(management.secretId).submit();
    await JobsList.visit();
    assert.ok(Layout.navbar.regionSwitcher.isPresent, 'the switcher is shown');
    assert.strictEqual(Layout.navbar.regionSwitcher.label, 'eu-1');
    await Layout.navbar.regionSwitcher.open();
    assert.deepEqual(
      Layout.navbar.regionSwitcher.links.map((l) => l.region),
      ['us-1']
    );
  });
});
