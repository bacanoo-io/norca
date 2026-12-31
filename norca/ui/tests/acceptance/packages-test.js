/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import {
  click,
  currentURL,
  fillIn,
  find,
  select,
  settled,
  visit,
  waitFor,
  waitUntil,
} from '@ember/test-helpers';
import { module, test } from 'qunit';
import { setupApplicationTest } from 'ember-qunit';
import { setupMirage } from 'ember-cli-mirage/test-support';
import { Response } from 'miragejs';
import a11yAudit, { STRICT } from 'nomad-ui/tests/helpers/a11y-audit';
import registerReleaseRoutes, {
  seedReleases,
} from 'nomad-ui/mirage/norca/releases';
import {
  useToken,
  lastBody,
  lastRequest,
  objectEvent,
  sendEvents,
} from 'nomad-ui/tests/helpers/norca';

const RELEASE = '/packages/platform/postgres-operator';

module('Acceptance | packages', function (hooks) {
  setupApplicationTest(hooks);
  setupMirage(hooks);

  hooks.beforeEach(function () {
    window.localStorage.clear();
    server.create('agent');
    server.create('node-pool');
    server.create('node');
    seedReleases(server);
  });

  test('the releases with package, revision, status, drift and signature', async function (assert) {
    useToken(null, 'management');
    await visit('/packages');

    assert.dom('[data-test-page-title]').hasText('Packages');
    assert.dom('[data-test-gutter-link="packages"]').exists();
    assert
      .dom('[data-test-release-list] [data-test-ui-table-row]')
      .exists({ count: 2 });
    assert.dom('[data-test-drift-alert]').includesText('1 release differs');
    const rows = [
      ...document.querySelectorAll(
        '[data-test-release-list] [data-test-ui-table-row]'
      ),
    ];
    assert.dom(rows[0]).includesText('observability');
    assert
      .dom(rows[0].querySelector('[data-test-release-drift]'))
      .hasText('drifted');
    assert
      .dom(rows[0].querySelector('[data-test-release-signature]'))
      .hasText('unsigned');
    assert
      .dom(rows[1].querySelector('[data-test-release-signature]'))
      .hasText('verified');
    assert
      .dom(rows[1].querySelector('[data-test-release-phase]'))
      .hasText('deployed');
    await a11yAudit(assert, STRICT);

    await visit('/');
    assert
      .dom('[data-test-warnings]')
      .includesText('Release observability differs from its revision');
  });

  test('the list follows the releases', async function (assert) {
    useToken(null, 'management');
    await visit('/packages');
    assert.dom('[data-test-release-row="observability"]').exists();

    const releases = server.db.norcaReleases;
    releases.remove(releases.findBy({ Name: 'observability' }).id);
    const event = (type) =>
      objectEvent('rigger.norca.io/Release', 'observability', 'platform', type);
    sendEvents(this.owner, '*', [event('CustomObjectEventRecorded')]);
    await settled();
    assert
      .dom('[data-test-release-row="observability"]')
      .exists('an entry of the event log is no change');
    sendEvents(this.owner, '*', [
      objectEvent('rigger.norca.io/Release', 'observability', 'platform'),
    ]);
    await waitUntil(() => !find('[data-test-release-row="observability"]'));
    assert.dom('[data-test-release-row="postgres-operator"]').exists();
  });

  test('a failed read keeps the releases', async function (assert) {
    useToken(null, 'management');
    await visit('/packages');
    server.get('/releases', () => new Response(500, {}, 'No cluster leader'));
    sendEvents(this.owner, '*', [
      objectEvent('rigger.norca.io/Release', 'observability', 'platform'),
    ]);
    await waitFor('[data-test-stale-notice]');
    assert.dom('[data-test-release-row="observability"]').exists();

    registerReleaseRoutes(server);
    await waitUntil(() => !find('[data-test-stale-notice]'));
    assert.dom('[data-test-release-row="observability"]').exists();
  });

  test('a release: resources, revisions, comparison, hooks and events', async function (assert) {
    useToken(null, 'management');
    await visit('/packages');
    await click('[data-test-release-link="postgres-operator"]');
    assert.strictEqual(currentURL(), RELEASE);

    assert.dom('[data-test-release-phase]').hasText('deployed');
    assert
      .dom('[data-test-release-resources] [data-test-ui-table-row]')
      .exists({ count: 5 });
    assert
      .dom('[data-test-release-history] [data-test-timeline-item]')
      .exists({ count: 3 });
    assert
      .dom('[data-test-release-history]')
      .includesText('post-upgrade hook failed');
    assert.dom('[data-test-compare-pack]').includesText('1.3.2 → 1.4.0');
    assert.dom('[data-test-release-compare]').includesText('replicas');
    assert.dom('[data-test-resource-change]').hasText('changed');
    await select('[data-test-compare-a]', '1');
    assert.dom('[data-test-compare-pack]').includesText('1.3.0 → 1.4.0');
    assert
      .dom('[data-test-release-hooks]')
      .includesText('postgres-operator-migrate');
    assert
      .dom('[data-test-release-events]')
      .includesText('revision 3 deployed');
    assert
      .dom('[data-test-release-details]')
      .includesText('Verified by the server');
    await a11yAudit(assert, STRICT);
  });

  test('drift is checked on request and explained', async function (assert) {
    useToken(null, 'management');
    await visit('/packages/platform/observability');
    assert.dom('[data-test-release-drift]').exists();
    await click('[data-test-check-drift]');
    assert
      .dom('[data-test-release-drift]')
      .includesText('job platform/log-shipper: modified');

    await visit(RELEASE);
    await click('[data-test-check-drift]');
    assert.dom('[data-test-release-in-sync]').includesText('match revision 3');
  });

  test('roll back previews the changes, then applies a new revision', async function (assert) {
    useToken(null, 'management');
    await visit(RELEASE);
    await click('[data-test-rollback]');

    assert.true(lastBody('POST', '/rollback').DryRun);
    assert.strictEqual(lastBody('POST', '/rollback').Revision, 1);
    assert.dom('[data-test-rollback-preview]').includesText('update');
    await a11yAudit(assert, STRICT);
    await click('[data-test-confirm-submit]');

    const body = lastBody('POST', '/rollback');
    assert.notOk(body.DryRun);
    assert.strictEqual(body.Revision, 1);
    assert
      .dom('[data-test-release-history] [data-test-timeline-item]')
      .exists({ count: 4 });
    assert.dom('[data-test-release-history]').includesText('rollback to 1');
  });

  test('tests run on request and the result is shown', async function (assert) {
    useToken(null, 'management');
    await visit(RELEASE);
    await click('[data-test-run-tests]');
    assert.ok(lastRequest('POST', '/release/postgres-operator/test'));
    assert.dom('[data-test-last-test]').includesText('passed');
  });

  test('uninstall needs the typed release name', async function (assert) {
    useToken(null, 'management');
    await visit(RELEASE);
    await click('[data-test-uninstall]');
    assert.dom('[data-test-confirm-submit]').isDisabled();
    await click('[data-test-skip-hooks] input');
    await fillIn('[data-test-confirm-typed]', 'postgres-operator');
    await click('[data-test-confirm-submit]');

    const request = lastRequest('DELETE', '/v1/release/postgres-operator');
    assert.ok(request.url.includes('no_hooks=true'));
    assert.strictEqual(currentURL(), '/packages');
    assert
      .dom('[data-test-release-list] [data-test-ui-table-row]')
      .exists({ count: 1 });
  });

  test('the values of the deployed revision are shown', async function (assert) {
    useToken(null, 'management');
    await visit(RELEASE);
    await click('[data-test-show-values]');
    const values = JSON.parse(
      document.querySelector('[data-test-release-values] pre').textContent
    );
    assert.strictEqual(values.replicas, 3, 'the deployed revision 3');
    assert
      .dom('[data-test-release-values]')
      .includesText('revision 3', 'the revision the values are of');
    await a11yAudit(assert, STRICT);
  });

  test('a release of the pack manager is rolled back and uninstalled, not upgraded', async function (assert) {
    useToken(null, 'management');
    await visit(RELEASE);
    assert
      .dom('[data-test-release-pack-manager]')
      .includesText('nothing upgrades this release');
    assert.dom('[data-test-upgrade-release]').doesNotExist();
    assert.dom('[data-test-rollback]').isEnabled();
    assert.dom('[data-test-uninstall]').exists();
    assert.notOk(
      server.pretender.handledRequests.find((r) => r.url.includes('pack-')),
      'no request to the routes of the pack manager'
    );
  });

  test('a token with read only sees the release without actions', async function (assert) {
    useToken({
      Namespaces: [
        {
          Name: 'platform',
          Capabilities: ['read-job'],
          Objects: [
            {
              Kind: 'rigger.norca.io/Release',
              Policy: 'read',
              Capabilities: [],
            },
          ],
        },
      ],
    });
    await visit(RELEASE);
    assert.dom('[data-test-check-drift]').exists();
    assert.dom('[data-test-show-values]').exists();
    assert.dom('[data-test-rollback]').doesNotExist();
    assert.dom('[data-test-uninstall]').doesNotExist();
    assert.dom('[data-test-run-tests]').doesNotExist();
  });

  test('without releases the list says how to install a package', async function (assert) {
    useToken(null, 'management');
    server.db.norcaReleases.remove();
    await visit('/packages');
    assert
      .dom('[data-test-ui-table-empty]')
      .includesText('norca rigger install');
  });
});
