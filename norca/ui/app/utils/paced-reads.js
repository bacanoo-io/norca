/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { waitForPromise } from '@ember/test-waiters';
import config from 'nomad-ui/config/environment';

// The pause between two reads (tests do not wait that long).
export const PAUSE_MS = config.environment === 'test' ? 10 : 1000;

// The longest pause after reads that failed one after the other.
const RETRY_MAX_MS = 30 * PAUSE_MS;

// The part of the pause after a failed read that is chance: all open pages see
// a failure at the same time, and must not read again at the same time.
const RETRY_CHANCE = 0.3;

/**
 * Reads the data of a view again after events, one read at a time and with a
 * pause between two of them: many events in a short time become few reads.
 *
 *   const reads = new PacedReads((isCurrent) => this.load(isCurrent));
 *   reads.now();      // reads at once: the first read, a resync
 *   reads.changed();  // an event came: reads at once, or after the pause
 *   reads.stop();     // the view is gone, or shows something else
 *
 * A read that throws has failed: it is tried again without an event, after a
 * pause that doubles each time. The read itself keeps the error for the view.
 *
 * An answer that comes after stop() belongs to what the view showed before:
 * isCurrent() is false then, and the read must not store it.
 */
export default class PacedReads {
  running = null;
  next = null;
  timer = null;
  isWanted = false;
  isStopped = false;
  failures = 0;

  constructor(read, { pause = PAUSE_MS } = {}) {
    this.read = read;
    this.pause = pause;
  }

  changed() {
    if (this.isStopped) return;
    if (this.running || this.timer) {
      this.isWanted = true;
      return;
    }
    this.start();
  }

  // Resolves to what the read returns, or to undefined if it failed. The read
  // begins after this call: one that runs already may have missed the last
  // change. All that ask while it runs get the same next read.
  now() {
    if (!this.running) return this.start();
    this.next = this.next || this.startNext();
    return this.next;
  }

  async startNext() {
    while (this.running) await this.running;
    this.next = null;
    return this.start();
  }

  stop() {
    this.isStopped = true;
    clearTimeout(this.timer);
    this.timer = null;
  }

  start() {
    clearTimeout(this.timer);
    this.timer = null;
    this.isWanted = false;
    // Not at once: tracked state must not change while a modifier installs.
    let hasFailed = false;
    const reading = Promise.resolve()
      .then(() =>
        this.isStopped ? undefined : this.read(() => !this.isStopped)
      )
      .catch(() => {
        hasFailed = true;
      });
    this.running = reading.then(() => this.rest(hasFailed));
    return waitForPromise(reading);
  }

  rest(hasFailed) {
    this.running = null;
    this.failures = hasFailed ? this.failures + 1 : 0;
    if (this.isStopped) return;
    if (hasFailed) this.isWanted = true;
    this.timer = setTimeout(() => {
      this.timer = null;
      if (this.isWanted) this.start();
    }, this.nextPause);
  }

  get nextPause() {
    if (!this.failures) return this.pause;
    const retry = PAUSE_MS * 2 ** (this.failures - 1);
    const pause = Math.max(this.pause, Math.min(retry, RETRY_MAX_MS));
    return Math.round(pause * (1 + RETRY_CHANCE * Math.random()));
  }
}
