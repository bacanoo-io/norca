/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Component from '@glimmer/component';
import { tracked } from '@glimmer/tracking';
import { inject as service } from '@ember/service';
import { action } from '@ember/object';
import { modifier } from 'ember-modifier';
import { waitForPromise } from '@ember/test-waiters';
import config from 'nomad-ui/config/environment';
import { errorMessage } from 'nomad-ui/utils/norca-api';
import {
  listBackups,
  listRestores,
  updateBackup,
  backupSize,
  formatSize,
  isSet,
  scheduleLabel,
  statusTone,
  TRIGGER_LABELS,
} from 'nomad-ui/utils/backups';
import LocalList from 'nomad-ui/utils/local-list';

const POLL_MS = 30000;

/**
 * The backups page: the state of the schedule, the restore requests that wait for approval and the backups, newest first.
 * Updates from the Backup topic of the event stream.
 */
export default class BackupsList extends Component {
  @service token;
  @service eventStream;
  @service abilities;
  @service notifications;

  @tracked result = {};
  @tracked isLoading = true;
  @tracked backupNowOpen = false;
  @tracked pinning = null;
  @tracked actionError = null;

  get canWrite() {
    return this.abilities.can('write backup');
  }

  columns = [
    { key: 'ID', label: 'Backup', sortable: true, hideable: false },
    { key: 'time', label: 'Completed', sortable: true },
    { key: 'triggerLabel', label: 'Trigger', sortable: true },
    { key: 'Status', label: 'Status', sortable: true },
    { key: 'size', label: 'Size', sortable: true },
    { key: 'destinations', label: 'Destinations' },
    { key: 'labels', label: 'Labels' },
    { key: 'pinned', label: 'Pinned', sortable: true },
  ];

  // Newest first until the user sorts by another column.
  list = new LocalList({
    sortBy: 'time',
    sortDescending: true,
    searchProps: ['ID', 'labelText', 'triggerLabel'],
  });

  get tableRows() {
    return this.list.rows(this.rows);
  }

  get schedule() {
    const r = this.result;
    const s = r.schedule || {};
    return {
      forbidden: r.forbidden,
      error: r.error,
      schedule: scheduleLabel(s),
      enabled: !!s.Enabled,
      destinations: (s.Destinations || []).join(', '),
      lastSuccess: isSet(s.LastSuccess) ? s.LastSuccess : null,
      lastSuccessID: s.LastSuccessID,
      lastError: s.LastError,
      nextDue: isSet(s.NextDue) ? s.NextDue : null,
      overdue: !!s.Overdue,
    };
  }

  get warning() {
    const s = this.schedule;
    return s.overdue || s.lastError ? s : null;
  }

  get pendingRestores() {
    return (this.result.restores || []).filter((x) => x.Status === 'pending');
  }

  get recentRestores() {
    return (this.result.restores || [])
      .slice()
      .sort((a, b) => (a.CreateTime < b.CreateTime ? 1 : -1))
      .slice(0, 5)
      .map((x) => ({ ...x, tone: statusTone(x.Status) }));
  }

  get rows() {
    return (this.result.backups || []).map((b) => ({
      ...b,
      size: backupSize(b),
      sizeLabel: formatSize(backupSize(b)),
      triggerLabel: TRIGGER_LABELS[b.Trigger] || b.Trigger,
      tone: statusTone(b.Status),
      time: isSet(b.CompletedAt) ? b.CompletedAt : b.StartedAt,
      labelList: Object.entries(b.Labels || {}).map(([k, v]) => `${k}=${v}`),
      labelText: Object.entries(b.Labels || {})
        .map(([k, v]) => `${k}=${v}`)
        .join(' '),
      pinned: b.Pinned ? 1 : 0,
      destinationList: (b.Destinations || []).map((d) => ({
        name: d.Name,
        status: d.Status,
        tone: statusTone(d.Status),
        error: d.Error,
      })),
    }));
  }

  get hasBackups() {
    return (this.result.backups || []).length > 0;
  }

  get emptyMessage() {
    const s = this.schedule;
    if (s?.enabled && s.nextDue) {
      return `No backup yet. The first scheduled backup runs ${new Date(
        s.nextDue
      ).toLocaleString()}, or start one manually.`;
    }
    return 'No backup yet. Configure a schedule in the backup block of the server configuration, or start one manually.';
  }

  async fetch() {
    const result = { backups: [], schedule: null, restores: [] };
    try {
      const { body, index } = await listBackups(this.token);
      result.backups = body?.Backups || [];
      result.schedule = body?.Schedule || null;
      result.index = index;
    } catch (e) {
      if (e.status === 403) result.forbidden = true;
      else result.error = errorMessage(e);
      return result;
    }
    try {
      const { body } = await listRestores(this.token);
      result.restores = body || [];
    } catch (e) {
      result.restores = [];
    }
    return result;
  }

  @action
  async load() {
    const result = await this.fetch();
    if (this.isDestroying || this.isDestroyed) return result;
    this.result = result;
    this.isLoading = false;
    return result;
  }

  live = modifier(() => {
    waitForPromise(Promise.resolve().then(() => this.load()));
    const unsubscribe = this.eventStream.subscribe({
      topics: ['Backup'],
      onEvents: () => waitForPromise(this.load()),
      onResync: async () => (await this.load())?.index || 0,
    });
    let timer = null;
    if (config.environment !== 'test') {
      timer = setInterval(() => {
        if (this.eventStream.stateFor('*') !== 'open')
          waitForPromise(this.load());
      }, POLL_MS);
    }
    return () => {
      unsubscribe();
      clearInterval(timer);
    };
  });

  @action
  openBackupNow() {
    this.backupNowOpen = true;
  }

  @action
  closeBackupNow() {
    this.backupNowOpen = false;
  }

  @action
  async backupStarted() {
    this.backupNowOpen = false;
    await this.load();
  }

  @action
  async togglePin(row) {
    this.pinning = row.ID;
    this.actionError = null;
    try {
      await updateBackup(this.token, row.ID, {
        Pinned: !row.Pinned,
      });
      await this.load();
    } catch (e) {
      this.actionError = `Could not ${row.Pinned ? 'unpin' : 'pin'} ${
        row.ID
      }: ${errorMessage(e)}`;
    } finally {
      this.pinning = null;
    }
  }

  @action
  dismissError() {
    this.actionError = null;
  }
}
