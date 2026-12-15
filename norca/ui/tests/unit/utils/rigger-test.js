/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { RIGGER_UNOWNED, riggerTakenResources } from 'nomad-ui/utils/rigger';

// The plan of a stack says what an apply takes over only with adopt: the
// resources of another release and those that exist and no release owns.
module('Unit | Util | rigger', function () {
  test('riggerTakenResources names each resource taken over', function (assert) {
    const plan = {
      release: { namespace: 'apps', name: 'db' },
      changes: [
        { kind: 'job', name: 'web', action: 'update' },
        {
          kind: 'acl_policy',
          name: 'reader',
          action: 'update',
          owner: RIGGER_UNOWNED,
        },
        { kind: 'job', name: 'old', action: 'update', owner: 'apps/legacy' },
      ],
    };

    assert.deepEqual(riggerTakenResources(plan), [
      'acl_policy reader of apps/db exists and no release owns it: the apply takes it over only with adopt',
      'job old of apps/db belongs to release apps/legacy: the apply takes it over only with adopt',
    ]);
    assert.deepEqual(
      riggerTakenResources({ release: plan.release }),
      [],
      'none without changes'
    );
  });
});
