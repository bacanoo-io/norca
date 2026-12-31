/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Component from '@glimmer/component';
import { tracked } from '@glimmer/tracking';
import { modifier } from 'ember-modifier';

export const STILL_RUNS_MS = 5000;

export default class UiStillRuns extends Component {
  @tracked isLong = false;

  wait = modifier(() => {
    const timer = setTimeout(() => (this.isLong = true), STILL_RUNS_MS);
    return () => clearTimeout(timer);
  });
}
