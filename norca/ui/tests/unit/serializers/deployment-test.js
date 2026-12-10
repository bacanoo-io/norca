/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { setupTest } from 'ember-qunit';
import DeploymentModel from 'nomad-ui/models/deployment';

module('Unit | Serializer | Deployment', function (hooks) {
  setupTest(hooks);
  hooks.beforeEach(function () {
    this.store = this.owner.lookup('service:store');
    this.subject = () => this.store.serializerFor('deployment');
  });

  const normalizationTestCases = [
    {
      name: 'Normal',
      in: {
        ID: 'test-deployment',
        JobID: 'test-job',
        Namespace: 'test-namespace',
        Status: 'canceled',
        TaskGroups: {
          taskGroup: {
            DesiredCanaries: 2,
          },
        },
      },
      out: {
        data: {
          id: 'test-deployment',
          type: 'deployment',
          attributes: {
            status: 'canceled',
            taskGroupSummaries: [
              {
                name: 'taskGroup',
                desiredCanaries: 2,
                placedCanaryAllocations: [],
              },
            ],
          },
          relationships: {
            allocations: {
              links: {
                related: '/v1/deployment/allocations/test-deployment',
              },
            },
            job: {
              data: {
                id: '["test-job","test-namespace"]',
                type: 'job',
              },
            },
            jobForLatest: {
              data: {
                id: '["test-job","test-namespace"]',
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
        ID: 'test-deployment',
        JobID: 'test-job',
        Namespace: 'test-namespace',
        Status: 'canceled',
        TaskGroups: {
          'one.two': {
            DesiredCanaries: 2,
          },
          'three.four': {
            DesiredCanaries: 3,
          },
        },
      },
      out: {
        data: {
          id: 'test-deployment',
          type: 'deployment',
          attributes: {
            status: 'canceled',
            taskGroupSummaries: [
              {
                name: 'one.two',
                desiredCanaries: 2,
                placedCanaryAllocations: [],
              },
              {
                name: 'three.four',
                desiredCanaries: 3,
                placedCanaryAllocations: [],
              },
            ],
          },
          relationships: {
            allocations: {
              links: {
                related: '/v1/deployment/allocations/test-deployment',
              },
            },
            job: {
              data: {
                id: '["test-job","test-namespace"]',
                type: 'job',
              },
            },
            jobForLatest: {
              data: {
                id: '["test-job","test-namespace"]',
                type: 'job',
              },
            },
          },
        },
      },
    },
  ];

  normalizationTestCases.forEach((testCase) => {
    test(`normalization: ${testCase.name}`, async function (assert) {
      assert.deepEqual(
        this.subject().normalize(DeploymentModel, testCase.in),
        testCase.out
      );
    });
  });

  test('normalization: the approval gate gets its times as dates', async function (assert) {
    const waiting = this.subject().normalize(DeploymentModel, {
      ID: 'gated',
      JobID: 'web',
      Status: 'pending',
      Gate: {
        WaitingSince: 1764932400123456789,
        Decision: '',
        DecidedBy: '',
        DecidedAt: 0,
      },
    }).data.attributes.gate;
    assert.deepEqual(waiting, {
      waitingSince: new Date(1764932400123),
      decision: '',
      decidedBy: '',
      decidedAt: null,
    });

    const decided = this.subject().normalize(DeploymentModel, {
      ID: 'gated',
      JobID: 'web',
      Status: 'running',
      Gate: {
        WaitingSince: 1764932400000000000,
        Decision: 'approved',
        DecidedBy: 'accessor-1',
        DecidedAt: 1764936000000000000,
      },
    }).data.attributes.gate;
    assert.equal(decided.decision, 'approved');
    assert.equal(decided.decidedBy, 'accessor-1');
    assert.deepEqual(decided.decidedAt, new Date(1764936000000));
  });
});
