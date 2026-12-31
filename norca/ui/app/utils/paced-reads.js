/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { waitForPromise } from '@ember/test-waiters';
import config from 'nomad-ui/config/environment';

// The pause between two reads (tests do not wait that long).
export const PAUSE_MS = config.environment === 'test' ? 10 : 1000;

/**
 * Reads the data of a view again after events, one read at a time and with a
 * pause between two of them: many events in a short time become few reads.
 *
 *   const reads = new PacedReads((isCurrent) => this.load(isCurrent));
 *   reads.now();      // reads at once: the first read, a resync
 *   reads.changed();  // an event came: reads at once, or after the pause
 *   reads.stop();     // the view is gone, or shows something else
 *
 * An answer that comes after stop() belongs to what the view showed before:
 * isCurrent() is false then, and the read must not store it.
 */
export default class PacedReads {
  running = null;
  timer = null;
  isWanted = false;
  isStopped = false;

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

  // Resolves to what the read returns. The read begins after this call: one
  // that runs already may have missed the last change.
  async now() {
    while (this.running) await this.running;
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
    const reading = Promise.resolve().then(() =>
      this.isStopped ? undefined : this.read(() => !this.isStopped)
    );
    const rest = () => this.rest();
    this.running = reading.then(rest, rest);
    return waitForPromise(reading);
  }

  rest() {
    this.running = null;
    if (this.isStopped) return;
    this.timer = setTimeout(() => {
      this.timer = null;
      if (this.isWanted) this.start();
    }, this.pause);
  }
}
