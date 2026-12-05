/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable ember/no-controller-access-in-routes */
import { inject as service } from '@ember/service';
import { later, next } from '@ember/runloop';
import Route from '@ember/routing/route';
import { AbortError } from '@ember-data/adapter/error';
import RSVP from 'rsvp';
import { action } from '@ember/object';
import classic from 'ember-classic-decorator';
import { unloadRegionData } from 'nomad-ui/utils/region-store';

@classic
export default class ApplicationRoute extends Route {
  @service config;
  @service system;
  @service store;
  @service token;
  @service router;

  queryParams = {
    region: {
      refreshModel: true,
    },
  };

  // The routes a visitor without a token may open on a cluster with ACLs:
  // the sign-in page, the return of an SSO sign-in (the tokens page with
  // the code and state of the provider) and the mock provider of the tests.
  // The substates (loading, error) of a transition are not pages.
  isOpen(transition) {
    const name = transition.to?.name || '';
    if (!name || /(^|[._-])(loading|error)$/.test(name)) return true;
    const to = transition.to;
    if (to.name === 'login' || to.name === 'oidc-mock') return true;
    return (
      to.name === 'settings.tokens' &&
      !!to.queryParams?.code &&
      !!to.queryParams?.state
    );
  }

  // Sends a visitor without a token to the sign-in page, and remembers the
  // page asked for. Returns whether it did.
  gate(transition) {
    if (!this.token.needsSignIn || this.isOpen(transition)) return false;
    const url = transition.intent?.url;
    if (url && !url.startsWith('/login')) this.token.loginRedirect = url;
    transition.abort();
    this.router.transitionTo('login');
    return true;
  }

  init() {
    super.init(...arguments);
    // Every transition after the start is checked too: a sign-out, an
    // expired token, a link followed without a token.
    this.router.on('routeWillChange', (transition) => {
      if (!transition.queryParamsOnly) this.gate(transition);
    });
    // The next page is there (also after a redirect): it is drawn. Not
    // for an aborted transition: that one rolls back to the page left,
    // whose records a region switch has unloaded.
    this.router.on('routeDidChange', (transition) => {
      if (transition?.isAborted) return;
      this.controllerFor('application').switchingRegion = false;
      this.abortedSwitches = 0;
    });
  }

  resetController(controller, isExiting) {
    if (isExiting) {
      controller.set('error', null);
    }
  }

  async beforeModel(transition) {
    let promises;

    // service:router#transitionTo can cause this to rerun because of refreshModel on
    // the region query parameter, this skips rerunning the detection/loading queries.
    if (transition.queryParamsOnly) {
      promises = Promise.resolve(true);
    } else {
      let exchangeOneTimeToken;

      if (transition.to.queryParams.ott) {
        exchangeOneTimeToken = this.get('token').exchangeOneTimeToken(
          transition.to.queryParams.ott
        );
      } else {
        exchangeOneTimeToken = Promise.resolve(true);
      }

      try {
        await exchangeOneTimeToken;
      } catch (e) {
        this.controllerFor('application').set('error', e);
      }

      const fetchSelfTokenAndPolicies = await this.get(
        'token.fetchSelfTokenAndPolicies'
      )
        .perform()
        .catch(() => {});

      const checkFuzzySearchPresence = this.get(
        'system.checkFuzzySearchPresence'
      )
        .perform()
        .catch();

      promises = await RSVP.all([
        this.get('system.regions'),
        this.get('system.defaultRegion'),
        fetchSelfTokenAndPolicies,
        checkFuzzySearchPresence,
      ]);

      // The token is known now: without one, a cluster with ACLs shows only
      // the sign-in page.
      this.token.set('checked', true);
      if (this.gate(transition)) return promises;
    }

    if (!this.get('system.shouldShowRegions')) return promises;

    const queryParam = transition.to.queryParams.region;
    const defaultRegion = this.get('system.defaultRegion.region');
    const currentRegion = this.get('system.activeRegion') || defaultRegion;

    // Only reset the store if the region actually changed. The signed-in
    // token, its roles and policies are kept until they are fetched from
    // the new region: without them every action the token's policies allow
    // would be hidden in between.
    const regionChanged =
      (queryParam && queryParam !== currentRegion) ||
      (!queryParam && currentRegion !== defaultRegion);
    if (regionChanged) {
      // A page is shown (a switch, not the start): it is taken down first.
      // Drawn again before the next page is there, it would read the
      // records unloaded here and crash the render.
      if (transition.from) {
        this.controllerFor('application').switchingRegion = true;
      }
      unloadRegionData(this.store, this.token);
    }

    this.set('system.activeRegion', queryParam || defaultRegion);

    // In the background, once the requests go to the new region.
    if (regionChanged) this.token.revalidateSelfToken();

    return promises;
  }

  // Model is being used as a way to propagate the region and
  // one time token query parameters for use in setupController.
  model(
    { region },
    {
      to: {
        queryParams: { ott },
      },
    }
  ) {
    return {
      region,
      hasOneTimeToken: ott,
    };
  }

  setupController(controller, { region, hasOneTimeToken }) {
    if (region === this.get('system.defaultRegion.region')) {
      next(() => {
        controller.set('region', null);
      });
    }

    super.setupController(...arguments);

    if (hasOneTimeToken) {
      // Hack to force clear the OTT query parameter
      later(() => {
        controller.set('oneTimeToken', '');
      }, 500);
    }
  }

  @action
  didTransition() {
    if (!this.get('config.isTest')) {
      window.scrollTo(0, 0);
    }
  }

  @action
  willTransition() {
    this.controllerFor('application').set('error', null);
  }

  // Where a region switch whose request was aborted goes instead: the
  // page it was going to, unless that page needs parameters (an ID), else
  // the dashboard; on a second abort the dashboard, and then no further
  // attempt (the spinner stays, the menu still works). Not
  // transition.retry(): the same request could abort again, in a loop.
  recoverAbortedSwitch(transition) {
    if (transition?.isAborted) return; // a newer transition takes over
    this.abortedSwitches = (this.abortedSwitches || 0) + 1;
    if (this.abortedSwitches > 2) return;
    let target = 'index';
    const to = transition?.to;
    if (this.abortedSwitches === 1 && to?.name) {
      let needsParams = false;
      for (let info = to; info; info = info.parent) {
        if (Object.keys(info.params || {}).length) needsParams = true;
      }
      if (!needsParams) target = to.name;
    }
    const region = this.get('system.activeRegion');
    // After the failed transition is done with: started from its error
    // handling, the router would take it for that same transition.
    next(() => {
      this.router.transitionTo(target, { queryParams: { region } });
    });
  }

  @action
  error(error, transition) {
    // switchingRegion stays set: the page left has no data any more, and
    // it must not be drawn again before a next page is there (the error
    // page wins over the spinner; routeDidChange clears it).
    if (error instanceof AbortError) {
      if (this.controllerFor('application').switchingRegion) {
        this.recoverAbortedSwitch(transition);
      }
      return;
    }
    if (
      error.errors?.any(
        (e) =>
          e.detail === 'ACL token expired' || e.detail === 'ACL token not found'
      )
    ) {
      this.token.reset();
      this.router.transitionTo('login');
    } else {
      this.controllerFor('application').set('error', error);
    }
  }
}
