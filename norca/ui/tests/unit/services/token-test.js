/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { setupTest } from 'ember-qunit';
import { settled, waitUntil } from '@ember/test-helpers';
import EmberObject from '@ember/object';
import Pretender from 'pretender';

module('Unit | Service | Token', function (hooks) {
  setupTest(hooks);

  hooks.beforeEach(function () {
    this.subject = function () {
      const token = this.owner.lookup('service:token');
      this.reloads = 0;
      token.reloadPage = () => this.reloads++;
      return token;
    };
    window.localStorage.clear();
  });

  hooks.beforeEach(function () {
    this.server = new Pretender(function () {
      this.get('/path', () => [200, {}, null]);
    });
  });

  hooks.afterEach(function () {
    this.server.shutdown();
    window.localStorage.clear();
  });

  test('authorizedRequest sends the URL as it is: every region is its own cluster', function (assert) {
    const token = this.subject();

    token.authorizedRequest('/path');
    assert.equal(this.server.handledRequests.pop().url, '/path');

    token.authorizedRequest('/path?query=param');
    assert.equal(this.server.handledRequests.pop().url, '/path?query=param');
  });

  test('authorizedRawRequest sends the URL as it is', function (assert) {
    const token = this.subject();

    token.authorizedRawRequest('/path');
    assert.equal(this.server.handledRequests.pop().url, '/path');
  });

  // What the browser does in every other tab after a change of the storage.
  function otherTab(change, key = 'nomadTokenSecret') {
    change(window.localStorage);
    window.dispatchEvent(new StorageEvent('storage', { key }));
  }

  test('a sign-out in another tab: the old token is not used, the page starts again', function (assert) {
    window.localStorage.nomadTokenSecret = 'old';
    const token = this.subject();
    const sent = () => {
      token.authorizedRequest('/path');
      const { requestHeaders } = this.server.handledRequests.pop();
      const name = Object.keys(requestHeaders).find(
        (header) => header.toLowerCase() === 'x-nomad-token'
      );
      return requestHeaders[name];
    };
    assert.equal(sent(), 'old');

    otherTab((storage) => storage.removeItem('nomadTokenSecret'));
    assert.strictEqual(sent(), undefined);
    assert.equal(this.reloads, 1);
  });

  test('a sign-in in another tab: its token is used', function (assert) {
    window.localStorage.nomadTokenSecret = 'old';
    const token = this.subject();
    assert.equal(token.secret, 'old');

    otherTab((storage) => (storage.nomadTokenSecret = 'new'));
    assert.equal(token.secret, 'new');
    assert.equal(this.reloads, 1);

    otherTab((storage) => storage.clear(), null);
    assert.strictEqual(token.secret, undefined);
    assert.equal(this.reloads, 2, 'also when the storage is emptied');
  });

  test('another change of the storage does nothing', function (assert) {
    window.localStorage.nomadTokenSecret = 'old';
    const token = this.subject();
    assert.equal(token.secret, 'old');

    otherTab((storage) => (storage.nomadTheme = 'dark'), 'nomadTheme');
    otherTab(() => {});
    assert.equal(token.secret, 'old');
    assert.equal(this.reloads, 0);
  });

  test('a check that runs during a sign-out in another tab does not store the old token', async function (assert) {
    let answer;
    const findSelf = () => new Promise((resolve) => (answer = resolve));
    this.owner.register('adapter:token', EmberObject.extend({ findSelf }));
    window.localStorage.nomadTokenSecret = 'old';
    const token = this.subject();
    const check = token.fetchSelfTokenAndPolicies.perform().catch(() => {});
    assert.equal(token.secret, 'old');
    await waitUntil(() => answer);

    otherTab((storage) => storage.removeItem('nomadTokenSecret'));
    answer({ secret: 'old' });
    await check;
    await settled();
    assert.strictEqual(window.localStorage.nomadTokenSecret, undefined);
    assert.strictEqual(token.secret, undefined);
  });
});
