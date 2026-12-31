/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

// Helpers of the acceptance tests of the new feature areas.

import {
  click,
  find,
  rerender,
  settled,
  waitFor,
  waitUntil,
} from '@ember/test-helpers';
import { Response } from 'miragejs';

// Signs in with a new token. With rulesJSON the token gets one policy with
// those parsed rules (as the agent returns them); type "management" passes
// every check.
export function useToken(rulesJSON, type = 'client') {
  const token = server.create('token', { type });
  if (rulesJSON) {
    const policy = server.create('policy', {
      id: `policy-${token.id}`,
      name: `policy-${token.id}`,
      rulesJSON,
    });
    token.policyIds = [policy.id];
    token.save();
  }
  window.localStorage.nomadTokenSecret = token.secretId;
  return token;
}

// The latest handled request with the method whose URL contains fragment.
export function lastRequest(method, fragment) {
  return server.pretender.handledRequests
    .filter((r) => r.method === method && r.url.includes(fragment))
    .pop();
}

// How many requests were sent for exactly this path, whatever the parameters.
export function countRequests(path) {
  return server.pretender.handledRequests.filter(
    (r) => r.url.split('?')[0] === path
  ).length;
}

// Gives events to the pages, as the event stream does: the tests have none.
export function sendEvents(owner, namespace, events) {
  owner
    .lookup('service:event-stream')
    .dispatch(namespace, { Index: 100, Events: events });
}

// The event of a change of an object, with the keys that the servers set.
export function objectEvent(
  kindRef,
  name,
  namespace = 'default',
  type = 'CustomObjectUpserted'
) {
  return {
    Topic: 'CustomObject',
    Type: type,
    Key: `${kindRef}/${name}`,
    FilterKeys: [kindRef],
    Namespace: namespace,
    Index: 100,
    Payload: {},
  };
}

// Holds back the timers with the given delay until release() runs them, so
// that a test of a pause does not depend on how fast it runs. restore() has to
// be called at the end.
export function holdTimers(delay) {
  const { setTimeout, clearTimeout } = window;
  const held = new Map();
  window.setTimeout = (run, ms, ...args) => {
    if (ms !== delay) return setTimeout.call(window, run, ms, ...args);
    const id = `held-${held.size}-${Math.random()}`;
    held.set(id, () => run(...args));
    return id;
  };
  window.clearTimeout = (id) => {
    if (!held.delete(id)) clearTimeout.call(window, id);
  };
  return {
    release() {
      const timers = [...held.values()];
      held.clear();
      timers.forEach((run) => run());
    },
    restore() {
      Object.assign(window, { setTimeout, clearTimeout });
    },
  };
}

// Clicks the button that sends the request of the open dialog, and checks that
// nothing closes the dialog until the answer is there, and that the dialog
// shows it. The answer is a failure: the button has the focus again, or the
// dialog if the button is off, and Enter does not close the dialog.
export async function assertStaysOpen(assert, button, method, path) {
  let answer;
  const response = new Promise((resolve) => (answer = resolve));
  server[method](path, () => response);
  const sent = click(button);
  await waitFor('[data-test-modal-close]:disabled');
  find('[role="dialog"]').dispatchEvent(
    new KeyboardEvent('keydown', { key: 'Escape', bubbles: true })
  );
  find('[data-test-modal]').click();
  await rerender();
  assert.dom('[role="dialog"]').exists('nothing closes it');
  answer(new Response(500, {}, 'No cluster leader'));
  await sent;
  assert.dom('[role="dialog"]').includesText('No cluster leader');
  assert
    .dom(find(button).disabled ? '[role="dialog"]' : button)
    .isFocused('for a second try');
  await click('[data-test-modal-close]');
  assert.dom('[role="dialog"]').doesNotExist('it closes again');
}

export function lastBody(method, fragment) {
  const request = lastRequest(method, fragment);
  return request ? JSON.parse(request.requestBody) : undefined;
}

// The texts an ECharts chart drew (SVG renderer). ECharts loads lazily
// outside the test waiters, so this waits until the chart has drawn text.
export async function chartTexts(selector) {
  const texts = () =>
    [...document.querySelectorAll(`${selector} svg text`)].map((t) =>
      t.textContent.trim()
    );
  await waitUntil(() => texts().length > 0, { timeout: 5000 });
  return texts();
}

// Replaces the text of the unified editor (Ui::Editor) and lets the change
// propagate.
export async function setEditorText(text) {
  const element = document.querySelector(
    '[data-test-unified-editor] .CodeMirror'
  );
  element.CodeMirror.setValue(
    typeof text === 'string' ? text : JSON.stringify(text, null, 2)
  );
  await settled();
}

// The parsed text of the unified editor.
export function editorJSON() {
  const element = document.querySelector(
    '[data-test-unified-editor] .CodeMirror'
  );
  return JSON.parse(element.CodeMirror.getValue());
}
