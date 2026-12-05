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
import queryString from 'query-string';
import fetch from 'nomad-ui/utils/fetch';
import classic from 'ember-classic-decorator';
import moment from 'moment';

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

  @task(function* () {
    const TokenAdapter = getOwner(this).lookup('adapter:token');
    try {
      var token = yield TokenAdapter.findSelf();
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

  // The records a region switch put back into the store (see
  // keepACLRecords); undefined while the fetched ones are current.
  @tracked restoredSelfToken = undefined;
  @tracked restoredPolicies = undefined;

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
  // global ACL records back at once: from then on the token and its
  // policies are these new records, until they are fetched again. An
  // undefined argument keeps what the tasks fetched.
  keepACLRecords(selfToken, policies) {
    this.restoredSelfToken = selfToken;
    this.restoredPolicies = policies;
  }

  async exchangeOneTimeToken(oneTimeToken) {
    const TokenAdapter = getOwner(this).lookup('adapter:token');

    const token = await TokenAdapter.exchangeOneTimeToken(oneTimeToken);
    this.secret = token.secret;
  }

  @task(function* () {
    try {
      if (this.selfToken) {
        // return yield this.selfToken.get('policies');
        let tokenPolicies = yield this.selfToken.get('policies');
        let rolePolicies = [];
        const roles = yield this.selfToken.get('roles');
        if (roles.length) {
          yield Promise.all(
            roles.map((role) => {
              return role.policies;
            })
          );
          rolePolicies = roles
            .map((role) => {
              return role.policies;
            })
            .map((policies) => policies.toArray())
            .flat();
        }
        return [...tokenPolicies.toArray(), ...rolePolicies];
      } else {
        let policy = yield this.store.findRecord('policy', 'anonymous');
        return [policy];
      }
    } catch (e) {
      return [];
    }
  })
  fetchSelfTokenPolicies;

  // Fetched again, the records of the tasks are current: the ones a region
  // switch restored are dropped once their replacement is there.
  @task(function* () {
    yield this.fetchSelfToken.perform();
    this.restoredSelfToken = undefined;
    this.kickoffTokenTTLMonitoring();
    if (this.aclEnabled) {
      yield this.fetchSelfTokenPolicies.perform();
    }
    this.restoredPolicies = undefined;
  })
  fetchSelfTokenAndPolicies;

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

  reset() {
    this.restoredSelfToken = undefined;
    this.restoredPolicies = undefined;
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
