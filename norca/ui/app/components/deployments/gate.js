/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Component from '@glimmer/component';
import { tracked } from '@glimmer/tracking';
import { inject as service } from '@ember/service';
import { action } from '@ember/object';
import { waitForPromise } from '@ember/test-waiters';
import { errorMessage } from 'nomad-ui/utils/norca-api';
import { allowsNamespace } from 'nomad-ui/utils/norca-acl';
import { deploymentAction, waitsForApproval } from 'nomad-ui/utils/deployments';

// An ACL token accessor ID. A decision through a workload identity records
// `alloc:<allocation ID>` instead, which is shown as given.
const ACCESSOR =
  /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

const ACTIONS = {
  run: { title: 'Could Not Approve Deployment', verb: 'approve deployments' },
  fail: { title: 'Could Not Reject Deployment', verb: 'reject deployments' },
};

/**
 * The approval gate of a deployment. While the deployment waits for
 * approval: since when and how long, and the actions Approve (PUT
 * /v1/deployment/run/<id>) and Reject (PUT /v1/deployment/fail/<id>, after a
 * confirmation), for tokens with submit-job in the namespace. After the
 * decision: approved or rejected, by whom (a token accessor, or
 * `alloc:<allocation ID>` for a workload identity) and when.
 *
 * Arguments: @deploymentId, @status, @gate (waitingSince, decision,
 * decidedBy, decidedAt: the deployment-gate fragment or deploymentGate()),
 * @namespace, @jobName, @version, @region (the active region by default),
 * @onChange (called after a decision), @onError (optional: receives
 * { title, description } of a failed approval instead of the inline alert),
 * @showDecision (false hides the decision once made).
 */
export default class DeploymentsGate extends Component {
  @service token;
  @service system;

  @tracked working = null;
  @tracked confirming = false;
  @tracked actionError = null;

  get region() {
    return this.args.region ?? (this.system.activeRegion || '');
  }

  get isWaiting() {
    return waitsForApproval(this.args.status, this.args.gate);
  }

  get decision() {
    return this.args.gate?.decision || '';
  }

  get decidedByToken() {
    return ACCESSOR.test(this.args.gate?.decidedBy || '');
  }

  get showDecision() {
    return this.args.showDecision !== false && !!this.decision;
  }

  get namespace() {
    return this.args.namespace || 'default';
  }

  get canDecide() {
    return allowsNamespace(this.token, this.namespace, 'submit-job');
  }

  @action
  approve() {
    this.actionError = null;
    return waitForPromise(this.decide('run'));
  }

  @action
  askReject() {
    this.actionError = null;
    this.confirming = true;
  }

  @action
  cancel() {
    this.confirming = false;
    this.actionError = null;
  }

  @action
  reject() {
    return waitForPromise(this.decide('fail'));
  }

  async decide(name) {
    this.working = name;
    try {
      await deploymentAction(
        this.token,
        this.region,
        name,
        this.args.deploymentId
      );
      this.confirming = false;
      await this.args.onChange?.();
    } catch (e) {
      const description =
        e.status === 403
          ? `Your ACL token does not grant permission to ${ACTIONS[name].verb}.`
          : errorMessage(e);
      if (name === 'run' && this.args.onError) {
        this.args.onError({ title: ACTIONS[name].title, description });
      } else {
        this.actionError = description;
      }
    } finally {
      this.working = null;
    }
  }
}
