/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { setupTest } from 'ember-qunit';
import Pretender from 'pretender';

module('Unit | Service | Token', function (hooks) {
  setupTest(hooks);

  hooks.beforeEach(function () {
    this.subject = function () {
      return this.owner.factoryFor('service:token').create();
    };
  });

  hooks.beforeEach(function () {
    this.server = new Pretender(function () {
      this.get('/path', () => [200, {}, null]);
    });
  });

  hooks.afterEach(function () {
    this.server.shutdown();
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
});
