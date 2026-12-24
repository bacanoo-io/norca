/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { run } from '@ember/runloop';
import { module, test } from 'qunit';
import { setupTest } from 'ember-qunit';

module('Unit | Model | allocation', function (hooks) {
  setupTest(hooks);
  hooks.beforeEach(function () {
    this.store = this.owner.lookup('service:store');
  });

  test("When the allocation's job version matches the job's version, the task group comes from the job.", function (assert) {
    const job = run(() =>
      this.store.createRecord('job', {
        name: 'this-job',
        version: 1,
        taskGroups: [
          {
            name: 'from-job',
            count: 1,
            task: [],
          },
        ],
      })
    );

    const allocation = run(() =>
      this.store.createRecord('allocation', {
        job,
        jobVersion: 1,
        taskGroupName: 'from-job',
        allocationTaskGroup: {
          name: 'from-allocation',
          count: 1,
          task: [],
        },
      })
    );

    assert.equal(allocation.get('taskGroup.name'), 'from-job');
  });

  test("When the allocation's job version does not match the job's version, the task group comes from the alloc.", function (assert) {
    const job = run(() =>
      this.store.createRecord('job', {
        name: 'this-job',
        version: 1,
        taskGroups: [
          {
            name: 'from-job',
            count: 1,
            task: [],
          },
        ],
      })
    );

    const allocation = run(() =>
      this.store.createRecord('allocation', {
        job,
        jobVersion: 2,
        taskGroupName: 'from-job',
        allocationTaskGroup: {
          name: 'from-allocation',
          count: 1,
          task: [],
        },
      })
    );

    assert.equal(allocation.get('taskGroup.name'), 'from-allocation');
  });

  test("When the allocation's job version does not match the job's version and the allocation has no task group, then task group is null", async function (assert) {
    const job = run(() =>
      this.store.createRecord('job', {
        name: 'this-job',
        version: 1,
        taskGroups: [
          {
            name: 'from-job',
            count: 1,
            task: [],
          },
        ],
      })
    );

    const allocation = run(() =>
      this.store.createRecord('allocation', {
        job,
        jobVersion: 2,
        taskGroupName: 'from-job',
      })
    );

    assert.equal(allocation.get('taskGroup.name'), null);
  });

  // An allocation that was replaced while its client was away, and that was kept when
  // the client came back, still names its replacement.
  const stopped = {
    desiredStatus: 'stop',
    desiredDescription: 'alloc not needed due to disconnected client reconnect',
  };
  [
    ['failed and rescheduled', 'failed', 'stop', {}, true],
    ['its client is away', 'unknown', 'run', {}, true],
    [
      'its client is away, the replacement failed and was replaced',
      'unknown',
      'run',
      { desiredStatus: 'stop', clientStatus: 'failed' },
      true,
    ],
    ['came back, the replacement was kept', 'complete', 'stop', {}, true],
    ['came back and was kept', 'running', 'run', stopped, false],
    ['was kept and failed later', 'failed', 'run', stopped, false],
    ['was kept and its job was stopped', 'complete', 'stop', stopped, false],
    ['was kept and its client is away again', 'unknown', 'run', stopped, false],
    [
      'was kept, the replacement had failed',
      'running',
      'run',
      { desiredStatus: 'stop', clientStatus: 'failed' },
      false,
    ],
    // The servers replace a failed allocation of a system job without stopping it.
    ['failed, of a system job', 'failed', 'run', {}, true],
    [
      'failed, of a system job, and so did its replacement',
      'failed',
      'run',
      { desiredStatus: 'stop', clientStatus: 'complete' },
      true,
      'system',
    ],
  ].forEach(
    ([name, clientStatus, desiredStatus, next, isReplaced, jobType]) => {
      const hasStopped = !isReplaced && clientStatus === 'failed';

      test(`isReplaced: ${name}`, function (assert) {
        const allocation = run(() =>
          this.store.createRecord('allocation', {
            clientStatus,
            desiredStatus,
            job: this.store.createRecord('job', { type: jobType || 'service' }),
            nextAllocation: this.store.createRecord('allocation', {
              clientStatus: 'running',
              desiredStatus: 'run',
              ...next,
            }),
          })
        );

        assert.strictEqual(allocation.isReplaced, isReplaced);
        assert.strictEqual(allocation.hasStoppedRescheduling, hasStopped);
        assert.strictEqual(!!allocation.hasRescheduleEvents, isReplaced);
      });
    }
  );

  test('isReplaced: an allocation without a replacement', function (assert) {
    const allocation = run(() =>
      this.store.createRecord('allocation', {
        clientStatus: 'failed',
        desiredStatus: 'stop',
      })
    );
    assert.false(allocation.isReplaced);
  });
});
