/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { _cancelTimers as cancelTimers, later } from '@ember/runloop';

/**
 * The monitor page asks for new output every second as long as it is open, and the test
 * helpers wait until no timer is left. So each request of the page is followed by a cancel
 * of the timers. A cancel at a fixed time after the start of the test would miss a page that
 * is slower, and the test would wait for ever.
 *
 * Call it after setupMirage.
 */
export default function stopMonitorPoll(hooks) {
  hooks.beforeEach(function () {
    const { pretender } = this.server;
    const handledRequest = pretender.handledRequest;
    pretender.handledRequest = function (verb, path) {
      if (path.startsWith('/v1/agent/monitor')) {
        later(cancelTimers, 500);
      }
      return handledRequest.apply(this, arguments);
    };
  });
}
