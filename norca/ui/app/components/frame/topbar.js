/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Component from '@glimmer/component';
import { inject as service } from '@ember/service';
import { action } from '@ember/object';
import { htmlSafe } from '@ember/template';
import { ALL_NAMESPACES } from 'nomad-ui/services/frame';

// The top bar: command palette, the links to the UIs of the other regions,
// namespace scope, notifications from the event stream, color theme, user
// and token.
export default class FrameTopbar extends Component {
  @service frame;
  @service system;
  @service token;
  @service store;
  @service router;

  // The region of this UI, shown on the region switcher.
  get region() {
    return this.system.agent?.get('config.Region') || 'Region';
  }

  get namespaceOptions() {
    const namespaces = (this.system.namespaces || [])
      .map((ns) => ns.get('name'))
      .filter(Boolean)
      .sort();
    return [
      { value: ALL_NAMESPACES, label: 'All namespaces' },
      ...namespaces.map((n) => ({ value: n, label: n })),
    ];
  }

  // Show the sign-in link or the token menu when ACLs are enabled, or when
  // the agent configuration cannot be read (ACLs on, no token yet).
  get aclEnabled() {
    return (
      !this.system.agent?.get('config') ||
      this.system.agent?.get('config.ACL.Enabled') === true
    );
  }

  get uiConfig() {
    return this.system.agent?.get('config.UI') || {};
  }

  get labelStyle() {
    const label = this.uiConfig.Label || {};
    return htmlSafe(
      `color: ${label.TextColor || 'inherit'}; background-color: ${
        label.BackgroundColor || 'transparent'
      };`
    );
  }

  @action
  signOut() {
    this.token.setProperties({ secret: undefined });
    // Clear out all data to ensure only data the anonymous token may see is shown.
    this.store.unloadAll();
    this.token.reset();
    // On a cluster with ACLs only the sign-in page is left.
    this.router.transitionTo(this.token.aclEnabled ? 'login' : 'jobs.index');
  }
}
