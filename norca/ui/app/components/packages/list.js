/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Component from '@glimmer/component';
import { tracked } from '@glimmer/tracking';
import { action } from '@ember/object';
import { inject as service } from '@ember/service';
import { modifier } from 'ember-modifier';
import { waitForPromise } from '@ember/test-waiters';
import config from 'nomad-ui/config/environment';
import { errorMessage } from 'nomad-ui/utils/norca-api';
import {
  listReleases,
  isDrifted,
  signature,
  phaseTone,
  RELEASE_KIND,
} from 'nomad-ui/utils/releases';
import LocalList from 'nomad-ui/utils/local-list';

const POLL_MS = 30000;

/**
 * The installed packages: the releases of the namespaces in scope with
 * package and version, revision, phase, drift and signature, and the tabs of Rigger (stacks, catalog, registries), which
 * installs and upgrades them.
 */
export default class PackagesList extends Component {
  @service token;
  @service frame;
  @service eventStream;

  @tracked result = {};
  @tracked isLoading = true;
  @tracked activeSection = 'releases';

  get sections() {
    return [
      {
        id: 'releases',
        label: 'Installed Releases',
        icon: 'package',
        count: this.isLoading ? undefined : this.rows.length,
      },
      { id: 'stacks', label: 'Stacks', icon: 'stack-2' },
      { id: 'catalog', label: 'Catalog', icon: 'layout-grid' },
      { id: 'registries', label: 'Registries', icon: 'database' },
    ];
  }

  @action
  setSection(sectionId) {
    this.activeSection = sectionId;
  }

  get namespace() {
    return this.frame.namespace || '*';
  }

  get scopeLabel() {
    return this.namespace === '*'
      ? 'All namespaces'
      : `Namespace ${this.namespace}`;
  }

  list = new LocalList({
    sortBy: 'name',
    searchProps: ['name', 'pack', 'Namespace'],
  });

  columns = [
    { key: 'name', label: 'Release', sortable: true, hideable: false },
    { key: 'pack', label: 'Package', sortable: true },
    { key: 'revision', label: 'Revision', sortable: true },
    { key: 'phase', label: 'Status', sortable: true },
    { key: 'driftLabel', label: 'Drift', sortable: true },
    { key: 'signatureLabel', label: 'Signature', sortable: true },
  ];

  get tableRows() {
    return this.list.rows(this.rows);
  }

  get rows() {
    return (this.result.releases || [])
      .map((rel) => {
        const pack = rel.Spec?.Pack || {};
        const drifted = isDrifted(rel);
        const sig = signature(rel);
        return {
          ...rel,
          name: rel.Name,
          pack: `${pack.Name || '?'} ${pack.Version || ''}`.trim(),
          revision: rel.Status?.Revision,
          phase: rel.Status?.Phase || 'pending',
          phaseTone: phaseTone(rel.Status?.Phase),
          drifted,
          driftLabel: drifted ? 'drifted' : 'in sync',
          signature: sig,
          signatureLabel: sig.label,
        };
      })
      .sort((a, b) => a.Name.localeCompare(b.Name));
  }

  get error() {
    return this.result.error;
  }

  get driftCount() {
    return this.rows.filter((r) => r.drifted).length;
  }

  async fetch() {
    try {
      const { body, index } = await listReleases(this.token, this.namespace);
      return { releases: body || [], index };
    } catch (e) {
      return {
        releases: [],
        error:
          e.status === 403
            ? `Your token cannot read releases here: it needs the read capability of object ${RELEASE_KIND}.`
            : errorMessage(e),
      };
    }
  }

  async load() {
    const result = await this.fetch();
    if (this.isDestroying || this.isDestroyed) return result;
    this.result = result;
    this.isLoading = false;
    return result;
  }

  setup = modifier((element, [namespace]) => {
    waitForPromise(Promise.resolve().then(() => this.load()));
    const unsubscribe = this.eventStream.subscribe({
      topics: [`CustomObject:${RELEASE_KIND}`],
      namespace,
      onEvents: () => waitForPromise(this.load()),
      onResync: async () => (await this.load())?.index || 0,
    });
    let poll = null;
    if (config.environment !== 'test') {
      poll = setInterval(() => {
        if (this.eventStream.stateFor(namespace) !== 'open')
          waitForPromise(this.load());
      }, POLL_MS);
    }
    return () => {
      unsubscribe();
      clearInterval(poll);
    };
  });
}
