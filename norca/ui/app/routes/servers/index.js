/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Route from '@ember/routing/route';

export default class ServersIndexRoute extends Route {
  setupController(controller) {
    super.setupController(...arguments);
    // The summary of the region (leader, Raft peers) loads after the server
    // list is shown.
    if (!controller.isForbidden) controller.refreshSummary();
  }
}
