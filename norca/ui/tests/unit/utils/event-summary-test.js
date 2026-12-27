/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { summarizeEvent } from 'nomad-ui/utils/event-summary';

module('Unit | Util | event-summary', function () {
  test('an object that is gone is not reported with its last status', function (assert) {
    assert.expect(15);

    const objects = {
      Allocation: { ID: 'a1b2-c3', JobID: 'web', ClientStatus: 'failed' },
      Evaluation: { ID: 'a1b2-c3', JobID: 'web', Status: 'failed' },
      Deployment: { ID: 'a1b2-c3', JobID: 'web', Status: 'failed' },
    };
    for (const [Topic, object] of Object.entries(objects)) {
      const event = { Topic, Key: object.ID, Payload: { [Topic]: object } };
      const failed = summarizeEvent({ ...event, Type: `${Topic}Updated` });
      assert.true(failed.notable, `${Topic} failed`);

      const gone = summarizeEvent({ ...event, Type: `${Topic}Deleted` });
      assert.strictEqual(gone.title, `${Topic} a1b2 deleted`);
      assert.strictEqual(gone.text, 'web');
      assert.false(gone.notable);
      assert.notOk(gone.route, 'there is no page to go to');
    }
  });
});
