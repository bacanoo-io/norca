/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

// The tone of a condition of an object. Some conditions say something good
// when they are True: False is the bad state. Some say something bad when they
// are True: a problem, or a step that is blocked. Some say that work is in
// progress: True is neither good nor bad. Of any other condition, such as one
// that the controller of a kind of your own sets, the UI does not know what
// True means: it is neutral.

// Conditions whose True is good, and whose False is a problem.
const TRUE_IS_GOOD = new Set([
  'Ready',
  // Node groups.
  'ProviderAvailable',
  'Provisioned',
  'NetworkCovered',
  // Releases.
  'HooksSucceeded',
]);

// Conditions whose True is a problem, with the tone of their True.
const TRUE_IS_BAD = {
  Degraded: 'danger',
  JoinFailing: 'danger',
  ForeignNode: 'warning',
  ScaleDownBlocked: 'warning',
  ScaleDownHeld: 'warning',
  DeletionBlocked: 'warning',
  RollBlocked: 'warning',
  RollBehind: 'warning',
  Drifted: 'warning',
  // Certificates: the last attempt to issue failed; the issuer does not
  // exist or its controller is away.
  Failed: 'danger',
  IssuerUnavailable: 'warning',
  // Tenants, volume requests and DNS records: a resource of the name that
  // is not the object's own; a namespace that still holds jobs or volumes.
  Conflict: 'warning',
  NamespaceNotEmpty: 'warning',
  // Tenants: a resource the tenant took over can't be given back as found.
  RestoreFailed: 'warning',
  // Snapshot schedules: the plugin can't take snapshots. Node groups: the
  // repair of a down node is held.
  Unsupported: 'warning',
  RepairHeld: 'warning',
};

// What some reasons of a condition mean for a person, by type and reason.
const REASON_HELP = {
  JoinFailing: {
    TooManyFailures:
      'Too many nodes in a row did not join. The group tries one again at the time that the message names (join.retry_after), or at once for a new template or a raised join.resume_generation.',
    WaitingForJoin:
      'Too many nodes in a row did not join, and one is on its way. When it joins, the group gets the rest of its nodes.',
    RetryDue:
      'Too many nodes in a row did not join, and the time to the next try is over. One node is tried as soon as the group needs one.',
  },
  RepairHeld: {
    TooManyDown:
      'Half or more of the nodes are down. They are replaced one at a time, the next one when the last replacement is ready.',
    ReplacementFailed:
      'The last replacement did not join or is down too. The next one takes its place at the time that the message names (repair.retry_after), or at once for a new template or rolling.generation.',
    NotReplaced:
      'Half or more of the nodes are down and none can be replaced now: they are protected, or no new node can be asked for.',
  },
};

// reasonHelp returns what the reason of a condition means, '' when its message has to do.
export function reasonHelp(type, reason) {
  return REASON_HELP[type]?.[reason] || '';
}

// Conditions whose True is work in progress.
const TRUE_IS_WORK = new Set([
  'Progressing',
  'Rolling',
  // Certificates: the first certificate or a renewal is under way.
  'Issuing',
  'Renewing',
]);

// Conditions that say how an object is set, neither good nor bad either way
// (a snapshot schedule that is suspended).
const SETTING = new Set(['Suspended']);

// conditionTone returns the tone of a condition of the type with the status
// ("True", "False" or "Unknown").
export function conditionTone(type, status) {
  const s = String(status);
  if (s !== 'True' && s !== 'False') return 'neutral';
  if (SETTING.has(type)) return 'neutral';
  if (Object.hasOwn(TRUE_IS_BAD, type))
    return s === 'True' ? TRUE_IS_BAD[type] : 'success';
  if (TRUE_IS_WORK.has(type)) return s === 'True' ? 'info' : 'neutral';
  if (TRUE_IS_GOOD.has(type)) return s === 'True' ? 'success' : 'danger';
  return 'neutral';
}

const rank = { danger: 3, warning: 2, info: 1, success: 0, neutral: 0 };

// worstCondition returns the type, the status and the tone of the condition
// of the list with the worst tone, danger before warning; null when none is
// a problem.
export function worstCondition(list) {
  let worst = null;
  for (const c of list || []) {
    const type = c.type || c.Type;
    const tone = conditionTone(type, c.status ?? c.Status);
    if (tone !== 'danger' && tone !== 'warning') continue;
    if (!worst || rank[tone] > rank[worst.tone])
      worst = { type, status: String(c.status ?? c.Status), tone };
  }
  return worst;
}
