/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { durationText } from 'nomad-ui/utils/metrics-format';

module('Unit | Utility | metrics-format durationText', function () {
  test('the boundaries of milliseconds, seconds and minutes', function (assert) {
    assert.expect(10);
    assert.strictEqual(durationText(0), '–', 'zero');
    assert.strictEqual(durationText(undefined), '–', 'no value');
    assert.strictEqual(durationText(250e6), '250 ms');
    assert.strictEqual(durationText(999.6e6), '1 s', 'not 1000 ms');
    assert.strictEqual(durationText(1e9), '1 s');
    assert.strictEqual(durationText(1.5e9), '1.5 s');
    assert.strictEqual(durationText(59.9e9), '59.9 s');
    assert.strictEqual(durationText(59.96e9), '1m', 'not 60 s');
    assert.strictEqual(durationText(60e9), '1m');
    assert.strictEqual(durationText(300e9), '5m');
  });
});
