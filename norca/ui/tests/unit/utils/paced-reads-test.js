/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import { module, test } from 'qunit';
import sinon from 'sinon';
import PacedReads, { PAUSE_MS } from 'nomad-ui/utils/paced-reads';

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

  hooks.beforeEach(function () {
    this.random = Math.random;
    Math.random = () => 0;
  });

  hooks.afterEach(function () {
    Math.random = this.random;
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

  test('a failed read is tried again without an event, after a pause that grows', async function (assert) {
    const reads = new PacedReads(this.reads.read, { pause: PAUSE_MS });
    const first = reads.now();
    await flush();
    const pauses = [1, 2, 4, 8, 16, 30, 30].map((n) => n * PAUSE_MS);
    for (const [i, pause] of pauses.entries()) {
      this.answers[i].reject(new Error('no answer'));
      await flush();
      reads.changed();
      this.clock.tick(pause - 1);
      await flush();
      assert.strictEqual(this.answers.length, i + 1, 'an event does not hurry');
      this.clock.tick(1);
      await flush();
      assert.strictEqual(this.answers.length, i + 2, `after ${pause} ms`);
    }
    assert.strictEqual(await first, undefined);

    this.answers.at(-1).resolve();
    await flush();
    this.clock.tick(60000);
    await flush();
    assert.strictEqual(this.answers.length, 8, 'a good read ends it');

    reads.changed();
    await flush();
    this.answers.at(-1).reject(new Error('no answer'));
    await flush();
    this.clock.tick(PAUSE_MS);
    await flush();
    assert.strictEqual(this.answers.length, 10, 'the pause begins small again');

    this.answers.at(-1).reject(new Error('no answer'));
    await flush();
    reads.stop();
    this.clock.tick(60000);
    await flush();
    assert.strictEqual(this.answers.length, 10, 'not after stop()');
  });

  test('a failed read is not tried again before the pause between two reads', async function (assert) {
    this.reads.changed();
    await flush();
    this.answers[0].reject(new Error('no answer'));
    await flush();
    this.clock.tick(999);
    await flush();
    assert.strictEqual(this.answers.length, 1);
    this.clock.tick(1);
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

  test('the pause after a failed read is longer by chance, the one after a good read is not', async function (assert) {
    Math.random = () => 0.5;
    this.reads.changed();
    await flush();
    this.answers[0].reject(new Error('no answer'));
    await flush();
    this.clock.tick(1149);
    await flush();
    assert.strictEqual(this.answers.length, 1);
    this.clock.tick(1);
    await flush();
    assert.strictEqual(this.answers.length, 2);

    this.answers[1].resolve();
    await flush();
    this.reads.changed();
    this.clock.tick(1000);
    await flush();
    assert.strictEqual(this.answers.length, 3);
  });

  test('all calls of now() during a read share the next one', async function (assert) {
    this.reads.now();
    await flush();
    const calls = [1, 2, 3].map(() => this.reads.now());
    this.answers[0].resolve();
    await flush();
    assert.strictEqual(this.answers.length, 2);

    const later = this.reads.now();
    this.answers[1].resolve('new');
    assert.deepEqual(await Promise.all(calls), ['new', 'new', 'new']);
    await flush();
    assert.strictEqual(this.answers.length, 3, 'a call after its begin');
    this.answers[2].resolve('newer');
    assert.strictEqual(await later, 'newer');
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
