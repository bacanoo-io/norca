/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Service, { inject as service } from '@ember/service';
import { computed } from '@ember/object';
import { tracked } from '@glimmer/tracking';
import { waitForPromise } from '@ember/test-waiters';
import { getOwner } from '@ember/application';
import { task, timeout } from 'ember-concurrency';
import queryString from 'query-string';
import fetch from 'nomad-ui/utils/fetch';
import classic from 'ember-classic-decorator';
import moment from 'moment';
import codesForError from 'nomad-ui/utils/codes-for-error';

const MINUTES_LEFT_AT_WARNING = 10;
const EXPIRY_NOTIFICATION_TITLE = 'Your access is about to expire';
@classic
export default class TokenService extends Service {
  @service store;
  @service system;
  @service router;
  @service notifications;

  aclEnabled = true;

  tokenNotFound = false;

  // Set once the token of the page was looked up at the start: until then
  // the sign-in gate (routes/application) does not know whether ACLs are on.
  checked = false;

  // The page asked for before the sign-in page, opened after the sign-in.
  get loginRedirect() {
    return window.sessionStorage.getItem('norcaLoginRedirect');
  }

  set loginRedirect(url) {
    if (url) {
      window.sessionStorage.setItem('norcaLoginRedirect', url);
    } else {
      window.sessionStorage.removeItem('norcaLoginRedirect');
    }
  }

  // A cluster with ACLs and no valid token: the UI shows the sign-in page.
  get needsSignIn() {
    return this.checked && this.aclEnabled && !this.selfToken;
  }

  @computed
  get secret() {
    return window.localStorage.nomadTokenSecret;
  }

  set secret(value) {
    if (value == null) {
      window.localStorage.removeItem('nomadTokenSecret');
    } else {
      window.localStorage.nomadTokenSecret = value;
    }
  }

  // Whether the last token lookup failed for another reason than an
  // answer about the token (not found, expired, ACLs off): a network or
  // server error, after which the records held stay.
  selfTokenFetchFailed = false;

  @task(function* () {
    const TokenAdapter = getOwner(this).lookup('adapter:token');
    this.selfTokenFetchFailed = false;
    try {
      var token = yield TokenAdapter.findSelf();
      this.secret = token.secret;
      return token;
    } catch (e) {
      const errors = e.errors ? e.errors.mapBy('detail') : [];
      let answered = false;
      if (errors.find((error) => error === 'ACL support disabled')) {
        this.set('aclEnabled', false);
        answered = true;
      }
      if (errors.find((error) => error === 'ACL token not found')) {
        this.set('tokenNotFound', true);
        answered = true;
      }
      if (errors.find((error) => error === 'ACL token expired')) {
        answered = true;
      }
      this.selfTokenFetchFailed = !answered;
      return null;
    }
  })
  fetchSelfToken;

  // What stands for the fetched token and policies: the records a region
  // switch put back into the store (keepACLRecords), or no token and no
  // policies after reset(); undefined while the fetched ones are current.
  @tracked restoredSelfToken = undefined;
  @tracked restoredPolicies = undefined;
  restoredRecords = [];

  @computed('fetchSelfToken.lastSuccessful.value', 'restoredSelfToken')
  get selfToken() {
    if (this.restoredSelfToken !== undefined) return this.restoredSelfToken;
    return this.fetchSelfToken.lastSuccessful?.value;
  }

  @computed('fetchSelfTokenPolicies.lastSuccessful.value', 'restoredPolicies')
  get selfTokenPolicies() {
    if (this.restoredPolicies !== undefined) return this.restoredPolicies;
    return this.fetchSelfTokenPolicies.lastSuccessful?.value;
  }

  // A region switch empties the store (utils/region-store) and pushes the
  // signed-in token, its roles and its policies back at once: from then on
  // they are these new records, until revalidateSelfToken (started by the
  // switch) has fetched them from the new region. An undefined argument
  // keeps what the tasks fetched. `records` are all the records pushed
  // back; the ones the new region no longer has are unloaded after the
  // revalidation.
  keepACLRecords(selfToken, policies, records = []) {
    this.restoredSelfToken = selfToken;
    this.restoredPolicies = policies;
    this.restoredRecords = records;
  }

  // After a region switch: fetches the token and its policies again, now
  // from the new region (the store adds the active region). A token the
  // region does not know (a local token of another region) is dropped like
  // on a full load: the sign-in page follows. A request that fails keeps
  // the records held, so the actions do not blink or disappear.
  revalidateSelfToken() {
    // Without ACLs there is no token to fetch.
    if (!this.aclEnabled) return Promise.resolve();
    return waitForPromise(
      this.fetchSelfTokenAndPolicies
        .perform({ keepOnFailure: true })
        .then(() => {
          if (this.needsSignIn) this.router.transitionTo('login');
        })
        .catch(() => {})
    );
  }

  // The restored records that are not the token, one of its roles or one
  // of its policies any more (deleted, or no longer granted) leave the
  // store.
  pruneRestoredRecords() {
    const records = this.restoredRecords;
    this.restoredRecords = [];
    if (!records.length) return;
    const keep = new Set();
    const token = this.selfToken;
    if (token) {
      keep.add(token);
      token
        .hasMany('roles')
        .ids()
        .forEach((id) => keep.add(this.store.peekRecord('role', id)));
    }
    (this.selfTokenPolicies || []).forEach((policy) => keep.add(policy));
    for (const record of records) {
      if (!keep.has(record) && !record.isDestroyed && !record.isDestroying) {
        record.unloadRecord();
      }
    }
  }

  async exchangeOneTimeToken(oneTimeToken) {
    const TokenAdapter = getOwner(this).lookup('adapter:token');

    const token = await TokenAdapter.exchangeOneTimeToken(oneTimeToken);
    this.secret = token.secret;
  }

  // Whether the last policy lookup failed (a network or server error, or a
  // 403): the policies it returned are then not all of the token's.
  policiesFetchFailed = false;

  // The held policies the last lookup found deleted (404) and unloaded.
  policiesGone = [];

  // Loads the records of the IDs one by one, from the server (records kept
  // across a region switch may be out of date). A 404 is an answer: the
  // server keeps the name of a deleted policy (or role) on the tokens and
  // roles that use it and skips it when it resolves the token, so the UI
  // drops it too and unloads a copy it held. Any other error marks the
  // lookup as failed.
  async reloadEach(type, ids) {
    const results = await Promise.allSettled(
      ids.map((id) => this.store.findRecord(type, id, { reload: true }))
    );
    const records = [];
    const gone = [];
    let failed = false;
    results.forEach((result, i) => {
      if (result.status === 'fulfilled') {
        records.push(result.value);
      } else if (codesForError(result.reason).includes('404')) {
        const held = this.store.peekRecord(type, ids[i]);
        if (held && !held.isDestroyed && !held.isDestroying) {
          gone.push(held);
          held.unloadRecord();
        }
      } else {
        failed = true;
      }
    });
    return { records, gone, failed };
  }

  // The token's policies and its roles' policies, each fetched once.
  @task(function* () {
    this.policiesFetchFailed = false;
    this.policiesGone = [];
    const token = this.selfToken;
    if (token) {
      const roles = yield this.reloadEach('role', token.hasMany('roles').ids());
      const policyIds = [
        ...new Set([
          ...token.hasMany('policies').ids(),
          ...roles.records.map((role) => role.hasMany('policies').ids()).flat(),
        ]),
      ];
      const policies = yield this.reloadEach('policy', policyIds);
      this.policiesFetchFailed = roles.failed || policies.failed;
      this.policiesGone = policies.gone;
      return policies.records;
    }
    const anonymous = yield this.reloadEach('policy', ['anonymous']);
    this.policiesFetchFailed = anonymous.failed;
    this.policiesGone = anonymous.gone;
    return anonymous.records;
  })
  fetchSelfTokenPolicies;

  // Fetched again, the records of the tasks are current: the ones a region
  // switch restored are dropped once their replacement is there. With
  // keepOnFailure (the revalidation after a region switch) a request that
  // fails keeps the restored ones. Restartable: a newer fetch (a region
  // switch during a sign-in) cancels the older one, which would otherwise
  // finish with the records the switch unloaded.
  @task({ restartable: true })
  *fetchSelfTokenAndPolicies({ keepOnFailure = false } = {}) {
    const restored =
      this.restoredSelfToken !== undefined ||
      this.restoredPolicies !== undefined;
    yield this.fetchSelfToken.perform();
    if (keepOnFailure && restored && this.selfTokenFetchFailed) return;
    this.restoredSelfToken = undefined;
    this.kickoffTokenTTLMonitoring();
    if (this.aclEnabled) {
      yield this.fetchSelfTokenPolicies.perform();
      if (keepOnFailure && restored && this.policiesFetchFailed) {
        // The policies held stay, but not the ones found deleted.
        const gone = new Set(this.policiesGone);
        if (this.restoredPolicies && gone.size) {
          this.restoredPolicies = this.restoredPolicies.filter(
            (policy) => !gone.has(policy)
          );
        }
        return;
      }
    }
    this.restoredPolicies = undefined;
    this.pruneRestoredRecords();
  }

  // All non Ember Data requests should go through authorizedRequest.
  // However, the request that gets regions falls into that category.
  // This authorizedRawRequest is necessary in order to fetch data
  // with the guarantee of a token but without the automatic region
  // param since the region cannot be known at this point.
  authorizedRawRequest(url, options = {}) {
    const credentials = 'include';
    const headers = {};
    const token = this.secret;

    if (token) {
      headers['X-Nomad-Token'] = token;
    }

    return fetch(url, Object.assign(options, { headers, credentials }));
  }

  authorizedRequest(url, options) {
    if (this.get('system.shouldIncludeRegion')) {
      const region = this.get('system.activeRegion');
      if (region && url.indexOf('region=') === -1) {
        url = addParams(url, { region });
      }
    }

    return this.authorizedRawRequest(url, options);
  }

  // Signed out: no token and no policies from now on, also for a check made
  // before the task state below is reset (the sign-in page right after a
  // sign-out), until the next fetch.
  reset() {
    this.restoredSelfToken = null;
    this.restoredPolicies = [];
    this.restoredRecords = [];
    this.fetchSelfToken.cancelAll({ resetState: true });
    this.fetchSelfTokenPolicies.cancelAll({ resetState: true });
    this.fetchSelfTokenAndPolicies.cancelAll({ resetState: true });
    this.monitorTokenTime.cancelAll({ resetState: true });
    window.localStorage.removeItem('nomadOIDCNonce');
    window.localStorage.removeItem('nomadOIDCAuthMethod');
  }

  kickoffTokenTTLMonitoring() {
    this.monitorTokenTime.perform();
  }

  @task(function* () {
    while (this.selfToken?.expirationTime) {
      const diff = new Date(this.selfToken.expirationTime) - new Date();
      // Let the user know at the 10 minute mark,
      // or any time they refresh with under 10 minutes left
      if (diff < 1000 * 60 * MINUTES_LEFT_AT_WARNING) {
        const existingNotification = this.notifications.queue?.find(
          (m) => m.title === EXPIRY_NOTIFICATION_TITLE
        );
        // For the sake of updating the "time left" message, we keep running the task down to the moment of expiration
        if (diff > 0) {
          if (existingNotification) {
            existingNotification.set(
              'message',
              `Your token access expires ${moment(
                this.selfToken.expirationTime
              ).fromNow()}`
            );
          } else {
            if (!this.expirationNotificationDismissed) {
              this.notifications.add({
                title: EXPIRY_NOTIFICATION_TITLE,
                message: `Your token access expires ${moment(
                  this.selfToken.expirationTime
                ).fromNow()}`,
                color: 'warning',
                sticky: true,
                customCloseAction: () => {
                  this.set('expirationNotificationDismissed', true);
                },
                customAction: {
                  label: 'Re-authenticate',
                  action: () => {
                    this.router.transitionTo('settings.tokens');
                  },
                },
              });
            }
          }
        } else {
          if (existingNotification) {
            existingNotification.setProperties({
              title: 'Your access has expired',
              message: `Your token will need to be re-authenticated`,
            });
          }
          this.monitorTokenTime.cancelAll(); // Stop updating time left after expiration
        }
      }
      yield timeout(1000);
    }
  })
  monitorTokenTime;
}

function addParams(url, params) {
  const paramsStr = queryString.stringify(params);
  const delimiter = url.includes('?') ? '&' : '?';
  return `${url}${delimiter}${paramsStr}`;
}
