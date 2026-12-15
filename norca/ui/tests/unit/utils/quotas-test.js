/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { limitFor } from 'nomad-ui/utils/quotas';
import { nearlyFullQuotas } from 'nomad-ui/utils/dashboard-data';

// Every region is its own cluster and applies only its own limit, also of
// a spec that holds a limit of another region.
module('Unit | Util | quotas', function () {
  const spec = {
    Name: 'team-a',
    Limits: [
      { Region: 'eu-1', Hash: 'h1', RegionLimit: { CPU: 1000 } },
      { Region: 'eu-2', Hash: 'h2', RegionLimit: { CPU: 100 } },
    ],
  };

  test('limitFor returns the limit of the region', function (assert) {
    assert.strictEqual(limitFor(spec, 'eu-2').Hash, 'h2');
    assert.strictEqual(limitFor(spec, 'eu-1').Hash, 'h1');
    assert.strictEqual(limitFor(spec, 'us-1'), null, 'none of the region');
    assert.strictEqual(limitFor({}, 'eu-1'), null);
  });

  test('nearlyFullQuotas checks the limit of the region only', function (assert) {
    const usages = [
      {
        Name: 'team-a',
        Used: { h2: { Region: 'eu-2', RegionLimit: { CPU: 95 } } },
      },
    ];
    assert.deepEqual(
      nearlyFullQuotas([spec], usages, 'eu-2').map((q) => q.name),
      ['team-a'],
      'the eu-2 limit is nearly full'
    );
    assert.deepEqual(nearlyFullQuotas([spec], usages, 'eu-1'), []);
  });
});
