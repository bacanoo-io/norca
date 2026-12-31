/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Component from '@glimmer/component';
import { tracked } from '@glimmer/tracking';
import { action } from '@ember/object';
import { guidFor } from '@ember/object/internals';
import { modifier } from 'ember-modifier';

/**
 * A modal dialog (Tabler markup, Ember behavior: no Bootstrap JavaScript).
 * Focus stays inside while open, Escape and the backdrop close it, focus
 * returns to the opener afterwards. The first element with the attribute
 * autofocus gets the focus, not the {{autofocus}} modifier: that one runs
 * before the dialog looks where the focus was.
 *
 *   {{#if this.isOpen}}
 *     <Ui::Modal @title="Stop job?" @onClose={{this.close}}>
 *       <:default>The job's allocations are stopped.</:default>
 *       <:footer>
 *         <Ui::Button {{on "click" this.close}}>Cancel</Ui::Button>
 *         <Ui::Button @variant="danger" {{on "click" this.stop}}>Stop</Ui::Button>
 *       </:footer>
 *     </Ui::Modal>
 *   {{/if}}
 *
 * While @isBusy is true, nothing closes the dialog: the request that runs goes
 * on, and its error needs a place. After some seconds the dialog says that it
 * still runs. What is in the block can say so too, with
 * the setBusy that the block gets (Ui::Editor calls it as its @onBusy):
 *
 *     <Ui::Modal @title="Change" @onClose={{this.close}} as |modal|>
 *       <Ui::Editor @onBusy={{modal.setBusy}} ... />
 *     </Ui::Modal>
 *
 * @size: sm, lg, xl. @tone: danger renders the status bar of dangerous
 * confirmations.
 */
export default class UiModal extends Component {
  titleId = `${guidFor(this)}-title`;

  @tracked isBlockBusy = false;

  get isBusy() {
    return !!this.args.isBusy || this.isBlockBusy;
  }

  @action
  setBusy(isBusy) {
    this.isBlockBusy = isBusy;
  }

  // The button that sends the request is off while it runs, and an element that
  // is off loses the focus: the keys then go to the page behind. The dialog
  // itself has the focus for the time. After a failure the button has it again,
  // for a second try, else the dialog keeps it. The cross never gets it: the
  // next Enter would close the dialog, and what was typed would be lost.
  wasBusy = false;
  pressed = null;

  keepFocus = modifier((dialog, [isBusy]) => {
    const active = document.activeElement;
    const isLost = active.disabled || !dialog.contains(active);
    if (isBusy && !this.wasBusy) {
      this.pressed = active.disabled && dialog.contains(active) ? active : null;
    }
    if (isBusy && isLost) dialog.focus();
    if (!isBusy && this.wasBusy && (isLost || active === dialog)) {
      const { pressed } = this;
      const canPress = pressed && !pressed.disabled && dialog.contains(pressed);
      (canPress ? pressed : dialog).focus();
    }
    this.wasBusy = isBusy;
  });

  get sizeClass() {
    return this.args.size ? `modal-${this.args.size}` : '';
  }

  @action
  close() {
    if (this.isBusy) return;
    this.args.onClose?.();
  }

  @action
  backdropClick(event) {
    if (
      event.target === event.currentTarget &&
      this.args.dismissible !== false
    ) {
      this.close();
    }
  }
}
