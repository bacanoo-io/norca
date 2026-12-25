/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { setupTest } from 'ember-qunit';
import JobSummaryModel from 'nomad-ui/models/job-summary';

module('Unit | Serializer | JobSummary', function (hooks) {
  setupTest(hooks);
  hooks.beforeEach(function () {
    this.store = this.owner.lookup('service:store');
    this.subject = () => this.store.serializerFor('job-summary');
  });

  const normalizationTestCases = [
    {
      name: 'Normal',
      in: {
        JobID: 'test-summary',
        Namespace: 'test-namespace',
        Summary: {
          taskGroup: {
            Complete: 0,
            Running: 1,
          },
        },
      },
      out: {
        data: {
          id: '["test-summary","test-namespace"]',
          type: 'job-summary',
          attributes: {
            taskGroupSummaries: [
              {
                name: 'taskGroup',
                completeAllocs: 0,
                runningAllocs: 1,
              },
            ],
          },
          relationships: {
            job: {
              data: {
                id: '["test-summary","test-namespace"]',
                type: 'job',
              },
            },
          },
        },
      },
    },

    {
      name: 'Dots in task group names',
      in: {
        JobID: 'test-summary',
        Namespace: 'test-namespace',
        Summary: {
          'one.two': {
            Complete: 0,
            Running: 1,
          },
          'three.four': {
            Failed: 2,
            Lost: 3,
          },
        },
      },
      out: {
        data: {
          id: '["test-summary","test-namespace"]',
          type: 'job-summary',
          attributes: {
            taskGroupSummaries: [
              {
                name: 'one.two',
                completeAllocs: 0,
                runningAllocs: 1,
              },
              {
                name: 'three.four',
                failedAllocs: 2,
                lostAllocs: 3,
              },
            ],
          },
          relationships: {
            job: {
              data: {
                id: '["test-summary","test-namespace"]',
                type: 'job',
              },
            },
          },
        },
      },
    },
  ];

  test('the work of a batch job goes to its groups', async function (assert) {
    const { data } = this.subject().normalize(JobSummaryModel, {
      JobID: 'work',
      Summary: { a: { Complete: 5 }, b: { Running: 1 } },
      Work: { a: { Desired: 3, Done: 2, Interrupted: 1, Failed: 1 } },
    });
    assert.deepEqual(data.attributes.taskGroupSummaries, [
      {
        name: 'a',
        completeAllocs: 5,
        desiredWork: 3,
        doneWork: 2,
        interruptedWork: 1,
        failedWork: 1,
      },
      { name: 'b', runningAllocs: 1 },
    ]);
  });

  normalizationTestCases.forEach((testCase) => {
    test(`normalization: ${testCase.name}`, async function (assert) {
      assert.deepEqual(
        this.subject().normalize(JobSummaryModel, testCase.in),
        testCase.out
      );
    });
  });
});
