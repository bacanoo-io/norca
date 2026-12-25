/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import hbs from 'htmlbars-inline-precompile';
import { findAll, find, render } from '@ember/test-helpers';
import { module, test } from 'qunit';
import startMirage from 'ember-cli-mirage/start-mirage';
import { setupRenderingTest } from 'ember-qunit';
import { componentA11yAudit } from 'nomad-ui/tests/helpers/a11y-audit';
import {
  formatScheduledHertz,
  formatScheduledBytes,
} from 'nomad-ui/utils/units';

module('Integration | Component | jobs/task-groups-table', function (hooks) {
  setupRenderingTest(hooks);

  hooks.beforeEach(function () {
    window.localStorage.clear();
    this.store = this.owner.lookup('service:store');
    this.server = startMirage(this.owner);
    this.server.create('namespace');
    this.server.create('node-pool');
  });

  hooks.afterEach(function () {
    this.server.shutdown();
  });

  const props = (job, options = {}) =>
    Object.assign(
      {
        job,
        sortProperty: 'name',
        sortDescending: true,
      },
      options
    );

  test('the job detail page should list all task groups', async function (assert) {
    assert.expect(2);

    this.server.create('job', {
      createAllocations: false,
    });

    await this.store.findAll('job').then((jobs) => {
      jobs.forEach((job) => job.reload());
    });

    const job = this.store.peekAll('job').get('firstObject');
    this.setProperties(props(job));

    await render(hbs`
      <Jobs::TaskGroupsTable
        @job={{this.job}}
        @sortBy={{this.sortProperty}}
        @sortDescending={{this.sortDescending}}
      />
    `);

    assert.equal(
      findAll('[data-test-task-group]').length,
      job.get('taskGroups.length'),
      'One row per task group'
    );

    await componentA11yAudit(this.element, assert);
  });

  test('a group of a batch job shows how much of its work is done', async function (assert) {
    const group = (name, work) => ({ name, summary: { name, ...work } });
    this.setProperties(
      props({
        taskGroups: [
          group('a', { desiredWork: 3, doneWork: 0, interruptedWork: 0 }),
          group('b', {
            desiredWork: 3,
            doneWork: 1,
            interruptedWork: 1,
            failedWork: 1,
          }),
          group('c', {}),
        ],
      })
    );

    await render(hbs`<Jobs::TaskGroupsTable @job={{this.job}} />`);

    assert.deepEqual(
      findAll('[data-test-task-group]').map((row) =>
        row
          .querySelector('[data-test-task-group-work]')
          ?.textContent.trim()
          .replace(/\s+/g, ' ')
      ),
      [
        '0 of 3 done',
        '1 of 3 done, 1 interrupted, not run again, 1 failed, not run again',
        undefined,
      ]
    );
  });

  test('each row in the task group table should show basic information about the task group', async function (assert) {
    this.server.create('job', {
      createAllocations: false,
    });

    const job = await this.store.findAll('job').then(async (jobs) => {
      return await jobs.get('firstObject').reload();
    });

    const taskGroups = await job.get('taskGroups');
    const taskGroup = taskGroups.sortBy('name').reverse().get('firstObject');

    this.setProperties(props(job));

    await render(hbs`
      <Jobs::TaskGroupsTable
        @job={{this.job}}
        @sortBy={{this.sortProperty}}
        @sortDescending={{this.sortDescending}}
      />
    `);

    const taskGroupRow = find('[data-test-task-group]');

    assert.equal(
      taskGroupRow
        .querySelector('[data-test-task-group-name]')
        .textContent.trim(),
      taskGroup.get('name'),
      'Name'
    );
    assert.equal(
      taskGroupRow
        .querySelector('[data-test-task-group-count]')
        .textContent.trim(),
      taskGroup.get('count'),
      'Count'
    );
    assert.equal(
      taskGroupRow
        .querySelector('[data-test-task-group-volume]')
        .textContent.trim(),
      taskGroup.get('volumes.length') ? 'Yes' : '',
      'Volumes'
    );
    assert.equal(
      taskGroupRow
        .querySelector('[data-test-task-group-cpu]')
        .textContent.trim(),
      `${formatScheduledHertz(taskGroup.get('reservedCPU'), 'MHz')}`,
      'Reserved CPU'
    );
    assert.equal(
      taskGroupRow
        .querySelector('[data-test-task-group-mem]')
        .textContent.trim(),
      `${formatScheduledBytes(taskGroup.get('reservedMemory'), 'MiB')}`,
      'Reserved Memory'
    );
    assert.equal(
      taskGroupRow
        .querySelector('[data-test-task-group-disk]')
        .textContent.trim(),
      `${formatScheduledBytes(taskGroup.get('reservedEphemeralDisk'), 'MiB')}`,
      'Reserved Disk'
    );
  });
});
