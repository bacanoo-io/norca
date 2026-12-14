/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Component from '@glimmer/component';
import { tracked } from '@glimmer/tracking';
import { inject as service } from '@ember/service';
import { action } from '@ember/object';
import { errorMessage } from 'nomad-ui/utils/norca-api';
import { startBackup } from 'nomad-ui/utils/backups';

/**
 * The manual backup dialog: an optional note (stored as the `note` label)
 * and pinning. The backup runs detached on the leader of the region; its
 * record appears when it completes (Backup event).
 */
export default class BackupsBackupNow extends Component {
  @service token;
  @service notifications;

  @tracked note = '';
  @tracked pin = false;
  @tracked isRunning = false;
  @tracked error = null;

  @action setNote(value) {
    this.note = value;
  }

  @action setPin(value) {
    this.pin = value;
  }

  @action
  async submit(event) {
    event?.preventDefault();
    this.isRunning = true;
    this.error = null;
    try {
      const labels = this.note.trim() ? { note: this.note.trim() } : {};
      const { body } = await startBackup(this.token, {
        labels,
        pin: this.pin,
      });
      this.notifications.add({
        title: `Backup ${body?.ID || ''} started`,
        message:
          'It appears in the list when it is uploaded to every destination.',
        color: 'success',
      });
      this.args.onStarted?.(body?.ID);
    } catch (e) {
      this.error = errorMessage(e);
    } finally {
      this.isRunning = false;
    }
  }
}
