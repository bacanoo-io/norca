/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import sinon from 'sinon';
import PacedReads from 'nomad-ui/utils/paced-reads';

// Lets what is resolved already run on, without a timer.
async function flush() {
  for (let i = 0; i < 20; i++) await Promise.resolve();
}

module('Unit | Utility | paced reads', function (hooks) {
  hooks.beforeEach(function () {
    this.clock = sinon.useFakeTimers({
      toFake: ['setTimeout', 'clearTimeout'],
    });
    // Every read waits for its answer.
    this.answers = [];
    this.checks = [];
    this.reads = new PacedReads(
      (isCurrent) => {
        this.checks.push(isCurrent);
        return new Promise((resolve, reject) =>
          this.answers.push({ resolve, reject })
        );
      },
      { pause: 1000 }
    );
  });

  hooks.afterEach(function () {
    this.reads.stop();
    this.clock.restore();
  });

  test('many events become one read at once and one after the pause', async function (assert) {
    for (let i = 0; i < 50; i++) this.reads.changed();
    await flush();
    assert.strictEqual(this.answers.length, 1, 'the first event reads at once');

    this.clock.tick(60000);
    await flush();
    assert.strictEqual(
      this.answers.length,
      1,
      'no second read while the first one runs'
    );

    this.answers[0].resolve();
    await flush();
    this.reads.changed();
    this.clock.tick(999);
    await flush();
    assert.strictEqual(this.answers.length, 1, 'then comes the pause');

    this.clock.tick(1);
    await flush();
    assert.strictEqual(this.answers.length, 2, 'and one read for all of them');

    this.answers[1].resolve();
    await flush();
    this.clock.tick(60000);
    await flush();
    assert.strictEqual(this.answers.length, 2, 'without events no read');

    this.reads.changed();
    await flush();
    assert.strictEqual(this.answers.length, 3, 'after the pause at once again');
  });

  test('a failed read does not end the reads', async function (assert) {
    const first = this.reads.now();
    await flush();
    this.reads.changed();
    this.answers[0].reject(new Error('no answer'));
    await assert.rejects(first, /no answer/);
    await flush();
    this.clock.tick(1000);
    await flush();
    assert.strictEqual(this.answers.length, 2);
  });

  test('now() reads without the pause, after the read that runs already', async function (assert) {
    this.reads.changed();
    await flush();
    const result = this.reads.now();
    await flush();
    assert.strictEqual(
      this.answers.length,
      1,
      'the read that runs may have missed the change'
    );

    this.answers[0].resolve('old');
    await flush();
    assert.strictEqual(this.answers.length, 2);
    this.answers[1].resolve('new');
    assert.strictEqual(await result, 'new');
  });

  test('after stop() nothing is read, and a late answer is not current', async function (assert) {
    this.reads.changed();
    this.reads.changed();
    await flush();
    assert.true(this.checks[0]());

    this.reads.stop();
    assert.false(this.checks[0]());
    this.answers[0].resolve();
    await flush();
    this.clock.tick(60000);
    this.reads.changed();
    assert.strictEqual(await this.reads.now(), undefined);
    await flush();
    assert.strictEqual(this.answers.length, 1);
  });
});
