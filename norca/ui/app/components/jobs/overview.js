/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Component from '@glimmer/component';
import { tracked } from '@glimmer/tracking';
import { action } from '@ember/object';
import { inject as service } from '@ember/service';
import { jobOwner } from 'nomad-ui/utils/job-owner';

export default class JobsOverview extends Component {
  @service system;

  // Errors of the operations of the status panel (promote, fail) and of the
  // approval gate (approve).
  @tracked error = null;

  @action
  handleError(error) {
    this.error = error;
    this.args.onError?.(error);
  }

  @action
  clearError() {
    this.error = null;
  }

  // After a decision on the approval gate of the latest deployment: the
  // deployment and the job (a rejection returns the job to the previous
  // version).
  @action
  async refreshDeployment() {
    const job = this.args.job;
    const deployment = await job.get('latestDeployment');
    await Promise.all([deployment?.reload(), job.reload()]);
  }

  get owner() {
    return jobOwner(this.args.job);
  }

  get payload() {
    return this.args.job.decodedPayload;
  }

  get payloadJSON() {
    try {
      return JSON.stringify(JSON.parse(this.payload), null, 2);
    } catch (e) {
      return null;
    }
  }
}
