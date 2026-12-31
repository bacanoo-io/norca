/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Service, { inject as service } from '@ember/service';
import { computed } from '@ember/object';
import { tracked } from '@glimmer/tracking';
import { getOwner } from '@ember/application';
import { task, timeout } from 'ember-concurrency';
import fetch from 'nomad-ui/utils/fetch';
import classic from 'ember-classic-decorator';
import moment from 'moment';
import codesForError from 'nomad-ui/utils/codes-for-error';

const MINUTES_LEFT_AT_WARNING = 10;
const EXPIRY_NOTIFICATION_TITLE = 'Your access is about to expire';
@classic
export default class TokenService extends Service {
  @service store;
  @service router;
  @service notifications;

  aclEnabled = true;

  tokenNotFound = false;

  // Set once the token of the page was looked up at the start: until then
  // the sign-in gate (routes/application) does not know whether ACLs are on.
  checked = false;

  init() {
    super.init(...arguments);
    this.storageChanged = this.storageChanged.bind(this);
    window.addEventListener('storage', this.storageChanged);
  }

  willDestroy() {
    window.removeEventListener('storage', this.storageChanged);
    super.willDestroy(...arguments);
  }

  // A sign-in or a sign-out in another tab: the browser has one token for all
  // of them. The page starts again with it, as what it shows, and its open
  // streams, belong to the token before. So does a shell in the window of exec:
  // it ends too, without a question. (No key: the storage was emptied.)
  storageChanged({ key }) {
    if (key !== null && key !== 'nomadTokenSecret') return;
    if (this.secret === window.localStorage.nomadTokenSecret) return;
    this.notifyPropertyChange('secret');
    // The answer to a check of the token before would store that one again.
    this.fetchSelfTokenAndPolicies.cancelAll();
    this.fetchSelfToken.cancelAll();
    this.reloadPage();
  }

  reloadPage() {
    window.location.reload();
  }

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
    const before = window.localStorage.nomadTokenSecret;
    if (value == null) {
      window.localStorage.removeItem('nomadTokenSecret');
    } else {
      window.localStorage.nomadTokenSecret = value;
    }
    // A sign-in or a sign-out: the agent configuration (the region links)
    // is read again with the new token.
    if (before !== window.localStorage.nomadTokenSecret) {
      getOwner(this).lookup('service:system')?.reloadAgent();
    }
  }

  @task(function* () {
    const TokenAdapter = getOwner(this).lookup('adapter:token');
    try {
      const sent = this.secret;
      var token = yield TokenAdapter.findSelf();
      // Another tab may have signed out or in since then, before this one has
      // heard of it: what it stored stays.
      if (window.localStorage.nomadTokenSecret === sent)
        this.secret = token.secret;
      return token;
    } catch (e) {
      const errors = e.errors ? e.errors.mapBy('detail') : [];
      if (errors.find((error) => error === 'ACL support disabled')) {
        this.set('aclEnabled', false);
      }
      if (errors.find((error) => error === 'ACL token not found')) {
        this.set('tokenNotFound', true);
      }
      return null;
    }
  })
  fetchSelfToken;

  // What stands for the fetched token and policies after reset(): no token
  // and no policies; undefined while the fetched ones are current.
  @tracked clearedSelfToken = undefined;
  @tracked clearedPolicies = undefined;

  @computed('fetchSelfToken.lastSuccessful.value', 'clearedSelfToken')
  get selfToken() {
    if (this.clearedSelfToken !== undefined) return this.clearedSelfToken;
    return this.fetchSelfToken.lastSuccessful?.value;
  }

  @computed('fetchSelfTokenPolicies.lastSuccessful.value', 'clearedPolicies')
  get selfTokenPolicies() {
    if (this.clearedPolicies !== undefined) return this.clearedPolicies;
    return this.fetchSelfTokenPolicies.lastSuccessful?.value;
  }

  async exchangeOneTimeToken(oneTimeToken) {
    const TokenAdapter = getOwner(this).lookup('adapter:token');

    const token = await TokenAdapter.exchangeOneTimeToken(oneTimeToken);
    this.secret = token.secret;
  }

  // Loads the records of the IDs one by one, from the server. A 404 is an
  // answer: the server keeps the name of a deleted policy (or role) on the
  // tokens and roles that use it and skips it when it resolves the token,
  // so the UI drops it too and unloads a copy it held.
  async reloadEach(type, ids) {
    const results = await Promise.allSettled(
      ids.map((id) => this.store.findRecord(type, id, { reload: true }))
    );
    const records = [];
    results.forEach((result, i) => {
      if (result.status === 'fulfilled') {
        records.push(result.value);
      } else if (codesForError(result.reason).includes('404')) {
        const held = this.store.peekRecord(type, ids[i]);
        if (held && !held.isDestroyed && !held.isDestroying) {
          held.unloadRecord();
        }
      }
    });
    return { records };
  }

  // The token's policies and its roles' policies, each fetched once.
  @task(function* () {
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
      return policies.records;
    }
    const anonymous = yield this.reloadEach('policy', ['anonymous']);
    return anonymous.records;
  })
  fetchSelfTokenPolicies;

  // Fetched again, the records of the tasks are current: what reset() set
  // in their place is dropped. Restartable: a newer fetch (a sign-in during
  // a running one) cancels the older one.
  @task({ restartable: true })
  *fetchSelfTokenAndPolicies() {
    yield this.fetchSelfToken.perform();
    this.clearedSelfToken = undefined;
    this.kickoffTokenTTLMonitoring();
    if (this.aclEnabled) {
      yield this.fetchSelfTokenPolicies.perform();
    }
    this.clearedPolicies = undefined;
  }

  // All non Ember Data requests should go through authorizedRequest.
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
    return this.authorizedRawRequest(url, options);
  }

  // Signed out: no token and no policies from now on, also for a check made
  // before the task state below is reset (the sign-in page right after a
  // sign-out), until the next fetch.
  reset() {
    this.clearedSelfToken = null;
    this.clearedPolicies = [];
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
