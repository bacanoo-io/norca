/**
 * Copyright (c) HashiCorp, Inc.
 * SPDX-License-Identifier: MPL-2.0
 */

import EmberObject from '@ember/object';
import { task, timeout } from 'ember-concurrency';
import TextDecoder from 'nomad-ui/utils/classes/text-decoder';
import { decode } from 'nomad-ui/utils/stream-frames';
import AbstractLogger from './abstract-logger';
import { fetchFailure } from './log';
import classic from 'ember-classic-decorator';

@classic
export default class PollLogger extends EmberObject.extend(AbstractLogger) {
  interval = 1000;

  // Keeps a character that two answers share.
  frameDecoder = new TextDecoder();

  start() {
    return this.poll.linked().perform();
  }

  stop() {
    return this.poll.cancelAll();
  }

  @task(function* () {
    const { interval, logFetch } = this;
    while (true) {
      const url = this.fullUrl;
      let response = yield logFetch(url).then((res) => res, fetchFailure(url));

      if (!response) {
        return;
      }

      let text = yield response.text();

      if (text) {
        const { offset, message } = decode(text, this.frameDecoder);
        if (offset !== undefined) this.set('endOffset', offset);
        if (message) this.write(message);
      }

      yield timeout(interval);
    }
  })
  poll;
}
