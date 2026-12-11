/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { module, test } from 'qunit';
import { checkSeries } from 'nomad-ui/utils/check-series';

module('Unit | Utility | check-series', function () {
  const table = [
    // the application values of the group
    ['app.inflight', 'norca.group.app.inflight'],
    ['group.app.inflight', 'norca.group.app.inflight'],
    ['app.queue.depth', 'norca.group.app.queue.depth'],
    // the values an operator reported for the group
    ['reported.queue_depth', 'norca.group.reported.queue_depth'],
    ['group.reported.queue_depth', 'norca.group.reported.queue_depth'],
    ['reported.queue.depth', 'norca.group.reported.queue.depth'],
    ['reported.queue_depth/web/api@default', null],
    ['group.reported.queue_depth/web/api@default', null],
    ['reported.', null],
    // the usage series of the group
    ['group.cpu', 'norca.group.cpu'],
    ['group.memory', 'norca.group.memory'],
    ['group.cpu_mhz', 'norca.group.cpu_mhz'],
    ['group.memory_mb', 'norca.group.memory_mb'],
    // the names of the plugin-based scaling
    ['norca.cpu', 'norca.group.cpu'],
    ['norca.memory', 'norca.group.memory'],
    ['norca.cpu_mhz', 'norca.group.cpu_mhz'],
    ['norca.memory_mb', 'norca.group.memory_mb'],
    // another group is not drawn on this page
    ['app.inflight/web/api@default', null],
    ['group.cpu/web/api@default', null],
    ['norca.cpu/web/api@default', null],
    // queries that name no series of the store
    ['taskgroup_avg_cpu', null],
    ['taskgroup_max_memory/web/api@default', null],
    ['avg_cpu', null],
    ['norca.taskgroup_cpu', null],
    ['norca.disk', null],
    ['app.', null],
    ['', null],
    [undefined, null],
    [null, null],
  ];

  table.forEach(([metric, expected]) => {
    test(`${JSON.stringify(metric)} reads ${JSON.stringify(
      expected
    )}`, function (assert) {
      assert.strictEqual(checkSeries(metric), expected);
    });
  });
});
