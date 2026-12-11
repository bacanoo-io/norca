/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { engineOf, isBoundsOnly, objectTargetOf } from 'nomad-ui/utils/scaling';

module('Unit | Utility | scaling', function () {
  test('a policy without a check only bounds the count', function (assert) {
    assert.true(isBoundsOnly({ Min: 1, Max: 3 }));
    assert.true(isBoundsOnly({ Policy: { cooldown: '2m' }, Checks: null }));
    assert.false(isBoundsOnly(null));
    assert.false(isBoundsOnly({ Checks: [{ Name: 'cpu' }] }));
    assert.false(isBoundsOnly({ Policy: { check: { cpu: {} } } }));
    assert.false(isBoundsOnly({ Policy: { target: { 'custom-object': {} } } }));
    assert.false(isBoundsOnly({ Target: { NodeGroup: 'workers' } }));
  });

  test('the engine of a policy as the Scaling page shows it', function (assert) {
    const checked = { Checks: [{ Name: 'cpu' }] };
    assert.strictEqual(engineOf(checked, true), 'builtin');
    assert.strictEqual(engineOf(checked, false), 'external');
    assert.strictEqual(engineOf({ Min: 1, Max: 3 }, true), 'bounds');
  });

  test('the custom object a policy scales', function (assert) {
    const target = { Namespace: 'prod', Job: 'db', Group: 'pg' };
    // the document as the servers return it: blocks are lists
    assert.deepEqual(
      objectTargetOf({
        Target: target,
        Policy: {
          target: [
            {
              'custom-object': [
                {
                  kind: 'db.example.com/PostgresCluster',
                  name: 'billing',
                  namespace: 'data',
                },
              ],
            },
          ],
        },
      }),
      {
        group: 'db.example.com',
        kind: 'PostgresCluster',
        name: 'billing',
        namespace: 'data',
      }
    );
    // without a namespace of its own, the object is in that of the policy
    assert.deepEqual(
      objectTargetOf({
        Target: target,
        Policy: {
          target: {
            'custom-object': {
              kind: 'db.example.com/PostgresCluster',
              name: 'billing',
            },
          },
        },
      }),
      {
        group: 'db.example.com',
        kind: 'PostgresCluster',
        name: 'billing',
        namespace: 'prod',
      }
    );
    assert.strictEqual(objectTargetOf({ Target: target, Policy: {} }), null);
    assert.strictEqual(objectTargetOf(null), null);
    assert.strictEqual(
      objectTargetOf({
        Target: target,
        Policy: { target: { 'custom-object': { kind: 'Bad', name: 'x' } } },
      }),
      null
    );
  });
});
