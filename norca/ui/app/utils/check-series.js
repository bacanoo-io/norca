/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

// The usage series of a task group in the metrics store.
const USAGE = ['cpu', 'memory', 'cpu_mhz', 'memory_mb'];

// The name of an application value or of a usage series.
const NAME = /^[A-Za-z0-9_][A-Za-z0-9_.-]*$/;

// The values reported for a custom object.
const OBJECT_REPORTED = 'norca.object.reported.';

/**
 * checkSeries returns the series of the metrics store that a check of a
 * scaling policy reads, or null when it reads none the page can draw.
 *
 *   app.x, group.app.x   norca.group.app.x   (an application value)
 *   reported.x,
 *   group.reported.x     norca.group.reported.x (a value an operator reported)
 *   group.cpu            norca.group.cpu     (a usage series of the group)
 *   norca.cpu            norca.group.cpu     (the usage names of the
 *                                             plugin-based scaling)
 *
 * In the policy of a custom object (object, see objectSeries) reported.x is
 * the value reported for the object, norca.object.reported.x, which is what
 * the decision reads; group.reported.x stays the value of the task group.
 *
 * A query with a suffix /<group>/<job>@<namespace> reads the series of
 * another group, which the page does not draw, and the other queries of the
 * plugin-based scaling (taskgroup_...) have no series in the store: both
 * give null.
 */
export function checkSeries(metric, object = null) {
  if (typeof metric !== 'string' || metric.includes('/')) return null;
  if (metric.includes('@')) return null;

  let rest;
  if (metric.startsWith('norca.')) {
    const name = metric.slice('norca.'.length);
    return USAGE.includes(name) ? `norca.group.${name}` : null;
  }
  if (object && metric.startsWith('reported.')) {
    const name = metric.slice('reported.'.length);
    return NAME.test(name) ? `${OBJECT_REPORTED}${name}` : null;
  }
  if (metric.startsWith('group.')) {
    rest = metric.slice('group.'.length);
  } else if (metric.startsWith('app.') || metric.startsWith('reported.')) {
    rest = metric;
  } else {
    return null;
  }
  for (const kind of ['app', 'reported']) {
    if (rest.startsWith(`${kind}.`)) {
      const name = rest.slice(kind.length + 1);
      return NAME.test(name) ? `norca.group.${kind}.${name}` : null;
    }
  }
  return NAME.test(rest) ? `norca.group.${rest}` : null;
}

/**
 * seriesParams returns the query parameters of the history of a series
 * checkSeries named: the labels of the object (ns, kind, name; ns is empty
 * for an object of a cluster-scoped kind) for a value reported for it, the
 * task group (namespace, job, group) for the others.
 */
export function seriesParams(metric, { namespace, job, group, object }) {
  if (object && metric.startsWith(OBJECT_REPORTED)) {
    return { metric, ns: object.ns, kind: object.kind, name: object.name };
  }
  return { metric, namespace, job, group };
}

/**
 * objectSeries returns the labels of the series of a custom object a policy
 * scales: target as objectTargetOf returns it, kind the object kind
 * (Namespaced tells whether its objects have a namespace; without the kind
 * the namespace of the target is kept).
 */
export function objectSeries(target, kind) {
  if (!target) return null;
  return {
    ns: kind && kind.Namespaced === false ? '' : target.namespace,
    kind: `${target.group}/${target.kind}`,
    name: target.name,
  };
}
