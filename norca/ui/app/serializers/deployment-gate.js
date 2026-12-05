/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import ApplicationSerializer from './application';
import classic from 'ember-classic-decorator';

// UnixNano to milliseconds for the date transform; an unset time (0) is null.
function nanosToMillis(nanos) {
  return nanos ? Math.floor(nanos / 1000000) : null;
}

@classic
export default class DeploymentGateSerializer extends ApplicationSerializer {
  normalize(typeHash, hash) {
    const times = hash && {
      ...hash,
      WaitingSince: nanosToMillis(hash.WaitingSince),
      DecidedAt: nanosToMillis(hash.DecidedAt),
    };
    return super.normalize(typeHash, times);
  }
}
