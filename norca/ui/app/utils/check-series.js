/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

// The usage series of a task group in the metrics store.
const USAGE = ['cpu', 'memory', 'cpu_mhz', 'memory_mb'];

// The name of an application value or of a usage series.
const NAME = /^[A-Za-z0-9_][A-Za-z0-9_.-]*$/;

/**
 * checkSeries returns the series of the metrics store that a check of a
 * scaling policy reads, or null when it reads none the page can draw.
 *
 *   app.x, group.app.x   norca.group.app.x   (an application value)
 *   group.cpu            norca.group.cpu     (a usage series of the group)
 *   norca.cpu            norca.group.cpu     (the usage names of the
 *                                             plugin-based scaling)
 *
 * A query with a suffix /<group>/<job>@<namespace> reads the series of
 * another group, which the page does not draw, and the other queries of the
 * plugin-based scaling (taskgroup_...) have no series in the store: both
 * give null.
 */
export function checkSeries(metric) {
  if (typeof metric !== 'string' || metric.includes('/')) return null;
  if (metric.includes('@')) return null;

  let rest;
  if (metric.startsWith('norca.')) {
    const name = metric.slice('norca.'.length);
    return USAGE.includes(name) ? `norca.group.${name}` : null;
  }
  if (metric.startsWith('group.')) {
    rest = metric.slice('group.'.length);
  } else if (metric.startsWith('app.')) {
    rest = metric;
  } else {
    return null;
  }
  const name = rest.startsWith('app.') ? rest.slice('app.'.length) : rest;
  if (!NAME.test(name)) return null;
  return rest.startsWith('app.')
    ? `norca.group.app.${name}`
    : `norca.group.${name}`;
}
