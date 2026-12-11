/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import ApplicationSerializer from './application';
import classic from 'ember-classic-decorator';

// The scaling block of a task group in a job: its ID is the ID of the scaling
// policy the servers registered for the group.
@classic
export default class GroupScalingSerializer extends ApplicationSerializer {
  attrs = {
    policyId: 'ID',
  };
}
