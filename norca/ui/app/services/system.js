/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Service, { inject as service } from '@ember/service';
import { computed } from '@ember/object';
import { tracked } from '@glimmer/tracking';
import { alias } from '@ember/object/computed';
import PromiseObject from '../utils/classes/promise-object';
import PromiseArray from '../utils/classes/promise-array';
import { namespace } from '../adapters/application';
import jsonWithDefault from '../utils/json-with-default';
import classic from 'ember-classic-decorator';
import { task } from 'ember-concurrency';

@classic
export default class SystemService extends Service {
  @service token;
  @service store;

  @computed
  get leader() {
    const token = this.token;

    return PromiseObject.create({
      promise: token
        .authorizedRequest(`/${namespace}/status/leader`)
        .then((res) => res.json())
        .then((rpcAddr) => ({ rpcAddr }))
        .then((leader) => {
          // Dirty self so leader can be used as a dependent key
          this.notifyPropertyChange('leader.rpcAddr');
          return leader;
        }),
    });
  }

  // The region of this UI, from /v1/regions: every region is its own
  // cluster, and the servers answer their own region, without a token.
  @tracked ownRegion = null;

  async loadOwnRegion() {
    if (this.ownRegion) return this.ownRegion;
    try {
      const res = await fetch(`/${namespace}/regions`);
      const regions = res.ok ? await res.json() : [];
      if (Array.isArray(regions) && regions[0]) this.ownRegion = regions[0];
    } catch (e) {
      // the region stays unknown; the page still works
    }
    return this.ownRegion;
  }

  // The agent configuration is read with the token of the session: it is
  // read again after a sign-in and a sign-out, for the region links.
  reloadAgent() {
    this.notifyPropertyChange('agent');
  }

  @computed
  get agent() {
    const token = this.token;
    return PromiseObject.create({
      promise: token
        .authorizedRawRequest(`/${namespace}/agent/self`)
        .then(jsonWithDefault({}))
        .then((agent) => {
          if (agent?.config?.Version) {
            const { Version, VersionPrerelease, VersionMetadata } =
              agent.config.Version;
            agent.version = Version;
            if (VersionPrerelease)
              agent.version = `${agent.version}-${VersionPrerelease}`;
            if (VersionMetadata)
              agent.version = `${agent.version}+${VersionMetadata}`;
          }
          // The Norca product version and the version of the Nomad code
          // base Norca derives from; agents that predate Norca report
          // neither.
          if (agent) {
            agent.norcaVersion = agent.norca_version || '';
            agent.nomadVersion = agent.nomad_version || agent.version || '';
          }
          return agent;
        }),
    });
  }

  // The links of the region switcher: the web UIs of the other regions,
  // from ui.region_urls of the agent configuration, sorted by region. Every
  // region is its own cluster with its own tokens: a link opens the UI of
  // the region, and this UI never asks another region. An entry of the own
  // region is left out.
  @computed('ownRegion', 'agent.config.{Region,UI.RegionURLs}')
  get regionLinks() {
    const urls = this.get('agent.config.UI.RegionURLs') || {};
    const own = this.ownRegion || this.get('agent.config.Region');
    return Object.keys(urls)
      .filter((region) => region !== own && /^https?:\/\//i.test(urls[region]))
      .sort()
      .map((region) => ({ region, url: urls[region] }));
  }

  @computed
  get namespaces() {
    return PromiseArray.create({
      promise: this.store
        .findAll('namespace')
        .then((namespaces) => namespaces.compact()),
    });
  }

  @computed('namespaces.[]')
  get shouldShowNamespaces() {
    const namespaces = this.namespaces.toArray();
    return (
      namespaces.length &&
      namespaces.some((namespace) => namespace.get('id') !== 'default')
    );
  }

  @task(function* () {
    try {
      const request = yield this.token.authorizedRequest('/v1/search/fuzzy', {
        method: 'POST',
        body: JSON.stringify({
          Text: 'feature-detection-query',
          Context: 'namespaces',
        }),
      });

      return request.ok;
    } catch (e) {
      return false;
    }
  })
  checkFuzzySearchPresence;

  @alias('checkFuzzySearchPresence.last.value') fuzzySearchEnabled;
}
