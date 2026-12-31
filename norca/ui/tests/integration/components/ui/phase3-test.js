/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

/* eslint-disable qunit/require-expect */
import { module, test } from 'qunit';
import { setupRenderingTest } from 'ember-qunit';
import {
  click,
  fillIn,
  focus,
  render,
  settled,
  triggerEvent,
  triggerKeyEvent,
  waitFor,
} from '@ember/test-helpers';
import { hbs } from 'ember-cli-htmlbars';
import { componentA11yAudit, STRICT } from 'nomad-ui/tests/helpers/a11y-audit';
import { holdTimers } from 'nomad-ui/tests/helpers/norca';
import { STILL_RUNS_MS } from 'nomad-ui/components/ui/still-runs';

module('Integration | Component | ui phase 3 additions', function (hooks) {
  setupRenderingTest(hooks);

  test('Ui::Confirm asks for the typed value before it confirms', async function (assert) {
    this.confirmed = null;
    this.closed = false;
    this.confirm = (typed) => (this.confirmed = typed);
    this.close = () => (this.closed = true);
    await render(hbs`
      <Ui::Confirm @title="Delete the release?" @confirmLabel="Delete" @typedValue="web"
        @onConfirm={{this.confirm}} @onClose={{this.close}}>
        Its resources are removed.
      </Ui::Confirm>`);

    assert.dom('[data-test-confirm-typed]').isFocused();
    assert.dom('[data-test-modal-title]').hasText('Delete the release?');
    assert
      .dom('[data-test-confirm-body]')
      .hasText('Its resources are removed.');
    assert.dom('[data-test-confirm-submit]').isDisabled().hasText('Delete');
    await componentA11yAudit(this.element, assert, STRICT);

    await fillIn('[data-test-confirm-typed]', 'we');
    assert.dom('[data-test-confirm-submit]').isDisabled();
    await fillIn('[data-test-confirm-typed]', 'web');
    await click('[data-test-confirm-submit]');
    assert.strictEqual(this.confirmed, 'web');

    await click('[data-test-confirm-cancel]');
    assert.true(this.closed);
  });

  test('Ui::Confirm without a typed value, with an error and while running', async function (assert) {
    this.running = false;
    this.calls = 0;
    this.confirm = () => this.calls++;
    await render(hbs`
      <Ui::Confirm @title="Roll back?" @tone="primary" @onConfirm={{this.confirm}}
        @isRunning={{this.running}} @error="409 another operation is running" />`);

    assert.dom('[data-test-confirm-typed]').doesNotExist();
    assert
      .dom('[data-test-confirm-error]')
      .hasText('409 another operation is running');
    assert.dom('[data-test-confirm-submit]').hasClass('btn-primary');
    await click('[data-test-confirm-submit]');
    assert.strictEqual(this.calls, 1);

    this.set('running', true);
    assert.dom('[data-test-confirm-submit]').isDisabled();
    assert.dom('[data-test-confirm-cancel]').isDisabled();
  });

  test('Ui::Confirm begins on Cancel and stays open while the request runs', async function (assert) {
    this.running = true;
    this.closed = 0;
    this.close = () => this.closed++;
    await render(hbs`
      <button type="button" data-test-opener>Open</button>
      {{#if this.isOpen}}
        <Ui::Confirm @title="Roll back?" @onClose={{this.close}} @isRunning={{this.running}} />
      {{/if}}`);
    this.set('isOpen', true);

    await triggerKeyEvent('[role="dialog"]', 'keydown', 'Escape');
    assert.dom('[data-test-modal-close]').isDisabled();
    await click('[data-test-modal]');
    assert.strictEqual(this.closed, 0, 'nothing closes a running operation');

    this.set('running', false);
    await triggerKeyEvent('[role="dialog"]', 'keydown', 'Escape');
    assert.strictEqual(this.closed, 1, 'Escape');
    await click('[data-test-modal-close]');
    assert.strictEqual(this.closed, 2, 'the cross');
    await click('[data-test-modal]');
    assert.strictEqual(this.closed, 3, 'the backdrop');

    this.set('isOpen', false);
    await focus('[data-test-opener]');
    this.set('isOpen', true);
    await settled();
    assert.dom('[data-test-confirm-cancel]').isFocused();
    this.set('isOpen', false);
    await settled();
    assert.dom('[data-test-opener]').isFocused('the focus goes back');
  });

  test('the focus stays in a dialog whose request fails', async function (assert) {
    this.running = false;
    this.run = () => this.set('running', true);
    await render(hbs`
      <button type="button" data-test-behind>Behind</button>
      <Ui::Confirm @title="Roll back?" @onConfirm={{this.run}} @onClose={{this.close}} @isRunning={{this.running}} />`);

    await focus('[data-test-confirm-submit]');
    await click('[data-test-confirm-submit]');
    assert.dom('[data-test-confirm-submit]').isDisabled();
    assert.dom('[role="dialog"]').isFocused('while the request runs');

    this.set('running', false);
    await settled();
    assert.dom('[data-test-confirm-submit]').isFocused('after the answer');

    await focus('[role="dialog"]');
    await triggerKeyEvent('[role="dialog"]', 'keydown', 'Tab', {
      shiftKey: true,
    });
    assert.dom('[data-test-confirm-submit]').isFocused('not the page behind');

    await click('[data-test-confirm-submit]');
    await focus('[data-test-behind]');
    this.set('running', false);
    await settled();
    assert.dom('[data-test-confirm-submit]').isFocused();
  });

  test('a form in a dialog: the focus after a failed request is not on the cross', async function (assert) {
    this.setProperties({ isBusy: false, isOff: false });
    this.save = (event) => {
      event.preventDefault();
      this.set('isBusy', true);
    };
    await render(hbs`
      <Ui::Modal @title="Registry" @isBusy={{this.isBusy}}>
        <form {{on "submit" this.save}}>
          <input aria-label="Name" data-test-name />
          <button type="submit" disabled={{or this.isBusy this.isOff}} data-test-save>Save</button>
        </form>
      </Ui::Modal>`);
    assert.dom('[data-test-modal-close]').isFocused('the first focus');

    await click('[data-test-save]');
    this.set('isBusy', false);
    await settled();
    assert.dom('[data-test-save]').isFocused('the button that was pressed');

    await click('[data-test-save]');
    this.setProperties({ isBusy: false, isOff: true });
    await settled();
    assert.dom('[role="dialog"]').isFocused('the button is off');

    this.set('isOff', false);
    await focus('[data-test-name]');
    await triggerEvent('form', 'submit');
    this.set('isBusy', false);
    await settled();
    assert.dom('[data-test-name]').isFocused('a focus that was not lost stays');
  });

  test('a dialog says after some seconds that its request still runs', async function (assert) {
    const timer = holdTimers(STILL_RUNS_MS);
    try {
      this.isBusy = true;
      await render(
        hbs`<Ui::Modal @title="Upgrade" @isBusy={{this.isBusy}}>Text</Ui::Modal>`
      );
      assert.dom('[data-test-still-runs]').doesNotExist('not at once');
      timer.release();
      await settled();
      assert.dom('[data-test-still-runs]').includesText('still runs');
      await componentA11yAudit(this.element, assert, STRICT);

      this.set('isBusy', false);
      await settled();
      assert.dom('[data-test-still-runs]').doesNotExist();
      this.set('isBusy', true);
      await settled();
      assert.dom('[data-test-still-runs]').doesNotExist('a new request');
    } finally {
      timer.restore();
    }
  });

  test('an editor keeps its dialog open while its change is submitted', async function (assert) {
    this.setProperties({ text: 'a = 2\n', closed: 0 });
    this.setText = (text) => this.set('text', text);
    this.close = () => this.closed++;
    this.submit = () =>
      new Promise((resolve, reject) => (this.refuse = reject));
    await render(hbs`
      <Ui::Modal @title="Rules" @onClose={{this.close}} as |modal|>
        <Ui::Editor @label="Rules" @language="hcl" @original="a = 1" @value={{this.text}}
          @onChange={{this.setText}} @onSubmit={{this.submit}} @onBusy={{modal.setBusy}} />
      </Ui::Modal>`);

    await click('[data-test-editor-review-button]');
    await click('[data-test-editor-submit]');
    assert.dom('[data-test-modal-close]').isDisabled();
    await triggerKeyEvent('[role="dialog"]', 'keydown', 'Escape');
    assert.strictEqual(this.closed, 0);

    this.refuse(new Error('no answer'));
    await waitFor('[data-test-editor-submit-error]');
    await settled();
    assert
      .dom('[data-test-editor-submit]')
      .isFocused('Enter tries again and does not close the dialog');
    await click('[data-test-modal-close]');
    assert.strictEqual(this.closed, 1);
  });

  test('Ui::Datagrid renders items and item blocks', async function (assert) {
    this.items = [
      { title: 'Engine', value: 'built-in' },
      { title: 'Raft index', value: 1834567, mono: true },
    ];
    await render(hbs`
      <Ui::Datagrid @items={{this.items}} as |grid|>
        <grid.Item @title="Status"><Ui::StatusIndicator @status="running" /></grid.Item>
      </Ui::Datagrid>`);

    assert.dom('[data-test-datagrid-item]').exists({ count: 3 });
    assert
      .dom('[data-test-datagrid-item="Engine"] [data-test-datagrid-value]')
      .hasText('built-in');
    assert
      .dom('[data-test-datagrid-item="Raft index"] [data-test-datagrid-value]')
      .hasClass('font-monospace');
    assert.dom('[data-test-datagrid-item="Status"]').includesText('running');
    await componentA11yAudit(this.element, assert, STRICT);
  });

  test('Ui::CodeBlock renders strings and objects and is focusable', async function (assert) {
    this.code = { spec: { replicas: 3 } };
    await render(hbs`<Ui::CodeBlock @label="Spec" @code={{this.code}} />`);

    assert.dom('[data-test-code-block] pre').hasAttribute('tabindex', '0');
    assert.dom('[data-test-code-block] pre').hasAttribute('aria-label', 'Spec');
    assert.strictEqual(
      this.element.querySelector('[data-test-code-block] pre').textContent,
      JSON.stringify(this.code, null, 2)
    );
    this.set('code', 'job.Type == "service"');
    assert.dom('[data-test-code-block]').hasText('job.Type == "service"');
    await componentA11yAudit(this.element, assert, STRICT);
  });
});
