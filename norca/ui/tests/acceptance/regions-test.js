/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import { currentURL, visit } from '@ember/test-helpers';
import { module, test } from 'qunit';
import { setupApplicationTest } from 'ember-qunit';
import { setupMirage } from 'ember-cli-mirage/test-support';
import a11yAudit from 'nomad-ui/tests/helpers/a11y-audit';
import JobsList from 'nomad-ui/tests/pages/jobs/list';
import ClientsList from 'nomad-ui/tests/pages/clients/list';
import Layout from 'nomad-ui/tests/pages/layout';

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

module('Acceptance | regions', function (hooks) {
  setupApplicationTest(hooks);
  setupMirage(hooks);

  hooks.beforeEach(function () {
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
    assert.notOk(document.title.includes('eu-1'), 'no region in the title');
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
});
