/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { setupTest } from 'ember-qunit';
import startMirage from 'ember-cli-mirage/start-mirage';

module('Unit | Adapter | Allocation', function (hooks) {
  setupTest(hooks);

  hooks.beforeEach(async function () {
    this.store = this.owner.lookup('service:store');
    this.subject = () => this.store.adapterFor('allocation');

    window.localStorage.clear();

    this.server = startMirage(this.owner);

    this.initialize = async (allocationId) => {
      this.server.create('namespace');

      this.server.create('node-pool');
      this.server.create('node');
      this.server.create('job', { createAllocations: false });
      this.server.create('allocation', { id: 'alloc-1' });
      this.system = this.owner.lookup('service:system');
      await this.system.get('namespaces');

      const allocation = await this.store.findRecord(
        'allocation',
        allocationId
      );
      this.server.pretender.handledRequests.length = 0;

      return allocation;
    };
  });

  hooks.afterEach(function () {
    this.server.shutdown();
  });

  const testCases = [
    {
      variation: '',
      id: 'alloc-1',
      task: 'task-name',
      path: 'some/path',
      ls: `GET /v1/client/fs/ls/alloc-1?path=${encodeURIComponent(
        'some/path'
      )}`,
      stat: `GET /v1/client/fs/stat/alloc-1?path=${encodeURIComponent(
        'some/path'
      )}`,
      stop: 'POST /v1/allocation/alloc-1/stop',
      restart: 'PUT /v1/client/allocation/alloc-1/restart',
    },
  ];

  testCases.forEach((testCase) => {
    test(`ls makes the correct API call ${testCase.variation}`, async function (assert) {
      const { pretender } = this.server;
      const allocation = await this.initialize(testCase.id);

      await this.subject().ls(allocation, testCase.path);
      const req = pretender.handledRequests[0];
      assert.equal(`${req.method} ${req.url}`, testCase.ls);
    });

    test(`stat makes the correct API call ${testCase.variation}`, async function (assert) {
      const { pretender } = this.server;
      const allocation = await this.initialize(testCase.id);

      await this.subject().stat(allocation, testCase.path);
      const req = pretender.handledRequests[0];
      assert.equal(`${req.method} ${req.url}`, testCase.stat);
    });

    test(`stop makes the correct API call ${testCase.variation}`, async function (assert) {
      const { pretender } = this.server;
      const allocation = await this.initialize(testCase.id);

      await this.subject().stop(allocation);
      const req = pretender.handledRequests[0];
      assert.equal(`${req.method} ${req.url}`, testCase.stop);
    });

    test(`restart makes the correct API call ${testCase.variation}`, async function (assert) {
      const { pretender } = this.server;
      const allocation = await this.initialize(testCase.id);

      await this.subject().restart(allocation);
      const req = pretender.handledRequests[0];
      assert.equal(`${req.method} ${req.url}`, testCase.restart);
    });

    test(`restart with optional task name makes the correct API call ${testCase.variation}`, async function (assert) {
      const { pretender } = this.server;
      const allocation = await this.initialize(testCase.id);

      await this.subject().restart(allocation, testCase.task);
      const req = pretender.handledRequests[0];
      assert.equal(`${req.method} ${req.url}`, testCase.restart);
      assert.deepEqual(JSON.parse(req.requestBody), {
        TaskName: testCase.task,
      });
    });
  });
});
