/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import {
  heldBands,
  heldTooltip,
  withGaps,
} from 'nomad-ui/components/metrics/scaling-overview';

const T = (s) => Date.parse(`2026-12-11T10:00:${String(s).padStart(2, '0')}Z`);
const pt = (s, v) => ({ Time: new Date(T(s)).toISOString(), Avg: v, Max: v });
const STEP = 10e3;

module('Unit | Component | scaling-overview', function () {
  test('heldBands: points 1, 1, 0 are one band from the first to the third time', function (assert) {
    const bands = heldBands(
      { cooldown: [pt(0, 1), pt(10, 1), pt(20, 0)] },
      { intervalMs: STEP, to: T(59) }
    );
    assert.deepEqual(bands, [{ from: T(0), to: T(20), reason: 'cooldown' }]);
  });

  test('heldBands: two reasons are two bands', function (assert) {
    const bands = heldBands(
      {
        cooldown: [pt(0, 1), pt(10, 0)],
        deployment: [pt(20, 1), pt(30, 1), pt(40, 0)],
      },
      { intervalMs: STEP, to: T(59) }
    );
    assert.deepEqual(bands, [
      { from: T(0), to: T(10), reason: 'cooldown' },
      { from: T(20), to: T(40), reason: 'deployment' },
    ]);
  });

  test('heldBands: a hold that stops without a 0 ends one interval after its last 1', function (assert) {
    const bands = heldBands(
      { cooldown: [pt(0, 0), pt(10, 1), pt(20, 1)] },
      { intervalMs: STEP, to: T(59) }
    );
    assert.deepEqual(bands, [{ from: T(10), to: T(30), reason: 'cooldown' }]);
  });

  test('heldBands: the end of a band is not past the end of the range', function (assert) {
    const bands = heldBands(
      { cooldown: [pt(40, 1), pt(50, 1)] },
      { intervalMs: STEP, to: T(55) }
    );
    assert.deepEqual(bands, [{ from: T(40), to: T(55), reason: 'cooldown' }]);
  });

  test('heldBands: a 1 after a gap without a 0 starts another band', function (assert) {
    const bands = heldBands(
      { cooldown: [pt(0, 1), pt(10, 1), pt(50, 1)] },
      { intervalMs: STEP, to: T(59) }
    );
    assert.deepEqual(bands, [
      { from: T(0), to: T(20), reason: 'cooldown' },
      { from: T(50), to: T(59), reason: 'cooldown' },
    ]);
  });

  test('heldBands: a downsampled bucket whose maximum is 1 counts as held', function (assert) {
    const bands = heldBands(
      {
        cooldown: [
          { Time: new Date(T(0)).toISOString(), Avg: 0.4, Max: 1 },
          pt(10, 0),
        ],
      },
      { intervalMs: STEP, to: T(59) }
    );
    assert.deepEqual(bands, [{ from: T(0), to: T(10), reason: 'cooldown' }]);
  });

  test('heldBands: a 0 after a gap closes the band one interval after the last 1', function (assert) {
    const late = {
      Time: new Date(T(0) + 100e3).toISOString(),
      Avg: 0,
      Max: 0,
    };
    const bands = heldBands(
      { cooldown: [pt(0, 1), late] },
      { intervalMs: STEP, to: T(0) + 200e3 }
    );
    assert.deepEqual(bands, [
      { from: T(0), to: T(0) + STEP, reason: 'cooldown' },
    ]);
  });

  test('heldBands: a 0 within two intervals closes the band at its time', function (assert) {
    const bands = heldBands(
      { cooldown: [pt(0, 1), pt(20, 0)] },
      { intervalMs: STEP, to: T(59) }
    );
    assert.deepEqual(bands, [{ from: T(0), to: T(20), reason: 'cooldown' }]);
  });

  test('heldTooltip: a reason with markup is text', function (assert) {
    assert.strictEqual(
      heldTooltip('<b>x</b> & "y"'),
      'held: &lt;b&gt;x&lt;/b&gt; &amp; &quot;y&quot;'
    );
    assert.strictEqual(heldTooltip('cooldown'), 'held: cooldown');
  });

  test('heldBands: no points or no 1 is no band', function (assert) {
    assert.deepEqual(heldBands({}, { intervalMs: STEP, to: T(59) }), []);
    assert.deepEqual(
      heldBands(
        { cooldown: [pt(0, 0), pt(10, 0)] },
        { intervalMs: STEP, to: T(59) }
      ),
      []
    );
    assert.deepEqual(
      heldBands({ cooldown: undefined }, { intervalMs: STEP, to: T(59) }),
      []
    );
  });

  test('withGaps: a missing stretch is a null point, not a zero', function (assert) {
    const data = withGaps({ Points: [pt(0, 2), pt(10, 2), pt(50, 3)] }, STEP);
    assert.deepEqual(data, [
      [T(0), 2],
      [T(10), 2],
      [T(20), null],
      [T(50), 3],
    ]);
  });

  test('withGaps: points of consecutive steps are left as they are', function (assert) {
    assert.deepEqual(withGaps({ Points: [pt(0, 2), pt(10, 3)] }, STEP), [
      [T(0), 2],
      [T(10), 3],
    ]);
    assert.deepEqual(withGaps(undefined, STEP), []);
  });
});
