/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import { apiRequest } from 'nomad-ui/utils/norca-api';

// The nodes of the node scaling operator (norca-nodescaler) as the UI shows
// them. What a node is (autoscaled, joining, being removed or replaced,
// outdated, unverified) comes from the status of its NodeGroup object:
// status.nodes, status.removal, status.rollout and status.strayNodes. The
// meta of a node only names the group to look in.

export const NODE_GROUP = { group: 'norca.io', kind: 'NodeGroup' };

/** The meta keys of a node the operator created. */
export const META = {
  createdBy: 'norca.created_by',
  group: 'norca.node_group',
  instance: 'norca.instance',
  createdAt: 'norca.created_at',
  revision: 'norca.node_group_revision',
  generation: 'norca.node_group_generation',
  certExpires: 'norca.cert_expires',
  replace: 'norca.scale.replace',
  protect: 'norca.scale.protect',
  leaving: 'norca.lb.leaving',
  // On a node that no provider made: the groups it stands by for.
  standby: 'norca.scale_standby',
};

const PHASES = {
  leaving: 'Leaving the load balancers',
  draining: 'Draining',
  settling: 'Checked for work',
  deleting: 'Deleting its instance',
  deleted: 'Instance deleted',
  surging: 'Waiting for its replacement',
  emptying: 'Waiting until empty',
};

function list(v) {
  return Array.isArray(v) ? v : [];
}

/**
 * The index of the nodes of the node groups. groups are NodeGroup objects
 * (as the objects API returns them). Returns
 *
 *   byNode:  node ID -> { group, instance, badges: [{label, color, title}] }
 *   groups:  [{ name, nodes, joining }] sorted by name, for the filter
 *   joining: group name -> [instances whose node has not joined]
 */
export function nodeIndex(groups) {
  const byNode = new Map();
  const summary = [];
  const joining = {};
  for (const g of groups || []) {
    const name = g.Name;
    const st = g.Status || {};
    const removal = st.removal || null;
    const replacing = new Map(
      list(st.rollout?.replacing).map((r) => [r.instance, r])
    );
    const outdated = new Set(list(st.rollout?.outdated));
    const ids = [];
    joining[name] = [];
    for (const rec of list(st.nodes)) {
      if (!rec.node) {
        if (rec.state === 'creating' || rec.state === 'running')
          joining[name].push(rec);
        continue;
      }
      const badges = [
        {
          label: 'Autoscaled',
          color: 'azure',
          title: `Created by the node scaling operator for node group ${name} (instance ${rec.instance})`,
        },
      ];
      if (rec.removing) {
        badges.push({
          label: 'Removing',
          color: 'orange',
          title: `Removed by a scale down: ${
            PHASES[rec.removing] || rec.removing
          }`,
        });
      }
      const rep = replacing.get(rec.instance);
      if (rep) {
        badges.push({
          label: 'Replacing',
          color: 'purple',
          title: `Replaced (${rep.reason}): ${PHASES[rep.phase] || rep.phase}`,
        });
      }
      if (rec.slow) {
        badges.push({
          label: 'Slow join',
          color: 'yellow',
          title: 'Joined after join.slow_after',
        });
      }
      // Outdated nodes are listed by name in the rollout.
      byNode.set(rec.node, {
        group: name,
        instance: rec.instance,
        outdated,
        badges,
      });
      ids.push(rec.node);
    }
    for (const s of list(st.strayNodes)) {
      if (!s.node) continue;
      byNode.set(s.node, {
        group: name,
        instance: s.instance,
        badges: [
          s.kind === 'foreign'
            ? {
                label: 'Unverified',
                color: 'red',
                title: `Carries the marks of node group ${name} (instance ${s.instance}) without a machine the operator asked for; it gets no new work`,
              }
            : {
                label: 'Instance gone',
                color: 'secondary',
                title: `Down, and its instance ${s.instance} of node group ${name} is gone`,
              },
        ],
      });
      ids.push(s.node);
    }
    if (removal?.node && !ids.includes(removal.node)) ids.push(removal.node);
    summary.push({ name, nodes: ids, joining: joining[name].length });
  }
  summary.sort((a, b) => a.name.localeCompare(b.name));
  return { byNode, groups: summary, joining };
}

/**
 * The badges of a node: those of the index, Outdated when the rollout of its
 * group lists its name, and Unverified for a node with the marks of a group
 * that the group does not know.
 */
export function nodeBadges(index, node, meta) {
  const entry = index?.byNode.get(node.id);
  if (entry) {
    const badges = [...entry.badges];
    if (entry.outdated?.has(node.name)) {
      badges.push({
        label: 'Outdated',
        color: 'yellow',
        title: 'The rollout of its node group will replace it',
      });
    }
    return badges;
  }
  const group = meta?.[META.group];
  if (group && meta?.[META.createdBy] === 'nodescaler' && index) {
    return [
      {
        label: 'Unverified',
        color: 'red',
        title: `Carries the marks of node group ${group}, which does not list it`,
      },
    ];
  }
  return [];
}

/** The node group of a node, by the index or by its meta. */
export function nodeGroupOf(index, node, meta) {
  return index?.byNode.get(node.id)?.group || meta?.[META.group] || null;
}

/**
 * A duration as the NodeGroup schema writes them ("45d", "720h", "1h30m")
 * in milliseconds; 0 when it can't be read.
 */
export function parseDuration(s) {
  if (!s || typeof s !== 'string') return 0;
  const units = { s: 1e3, m: 6e4, h: 3.6e6, d: 8.64e7 };
  let total = 0;
  let rest = s;
  const re = /^(\d+)([smhd])/;
  while (rest.length) {
    const m = re.exec(rest);
    if (!m) return 0;
    total += Number(m[1]) * units[m[2]];
    rest = rest.slice(m[0].length);
  }
  return total;
}

/** FNV-1a, 32 bit, of the UTF-8 bytes of s: the hash of the operator. */
export function fnv32a(s) {
  let h = 0x811c9dc5;
  for (const b of new TextEncoder().encode(s)) {
    h ^= b;
    h = Math.imul(h, 0x01000193) >>> 0;
  }
  return h >>> 0;
}

/** The fixed share of the jitter of a node, in [0, 1). */
export function jitterOf(name) {
  return (fnv32a(name) % 10000) / 10000;
}

/**
 * When the operator replaces a node by its age, as it computes it:
 *
 *   soft: the soft limit, rolling.max_node_age (or three quarters of the
 *         life of its certificate) less the jitter of the node;
 *   hard: the hard limit, a twelfth of the life of its certificate before
 *         it expires.
 *
 * meta is the meta of the node, spec the spec of its group (may be null),
 * name the name of its instance. Returns dates or null.
 */
export function replacementTimes(meta, spec, name) {
  const created = Date.parse(meta?.[META.createdAt] || '');
  const expires = Date.parse(meta?.[META.certExpires] || '');
  const out = { created: null, expires: null, soft: null, hard: null };
  if (!Number.isNaN(created)) out.created = new Date(created);
  if (!Number.isNaN(expires)) out.expires = new Date(expires);
  if (out.created && out.expires) {
    const life = expires - created;
    if (life > 0) out.hard = new Date(expires - life / 12);
  }
  let maxAge = parseDuration(spec?.rolling?.max_node_age);
  if (!maxAge && out.created && out.expires) {
    maxAge = ((expires - created) * 3) / 4;
  }
  if (maxAge > 0 && out.created) {
    let jitter = 0.15;
    const m = /^(\d{1,2})%$/.exec(spec?.rolling?.jitter || '');
    if (m) jitter = Number(m[1]) / 100;
    out.soft = new Date(created + maxAge * (1 - jitter * jitterOf(name || '')));
  }
  return out;
}

/** A readable phase of a removal or a replacement. */
export function phaseLabel(phase) {
  return PHASES[phase] || phase || '';
}

/**
 * A min or max of a node group as the servers read it: at least 1, also a 0
 * that was stored before; fallback when it is left out.
 */
export function atLeastOne(value, fallback) {
  return value === undefined || value === null ? fallback : Math.max(value, 1);
}

const ONE_NODE =
  'must be at least 1: a node group always has one node, which shows what its machines are';

// The properties of a group or of a window with min and max from 1, but for
// the fields that are stored below 1: the servers take those again.
function fromOne(properties, stored) {
  const out = { ...properties };
  for (const key of ['min', 'max']) {
    if (out[key] && !(stored?.[key] < 1))
      out[key] = { ...out[key], minimum: 1, minimumMessage: ONE_NODE };
  }
  return out;
}

// What the operator takes when the fields are left out: repair.after, and retry_after of
// repair and of join.
const REPAIR_AFTER = '15m';
const RETRY_AFTER = '1h';
const MAX_FAILURES = 3;

// The blocks with a retry_after, and whose nodes a group waits for. The servers refuse a
// retry_after out of these limits.
const RETRY_BLOCKS = { repair: 'are down', join: 'did not join' };

function retryAfterProblem(what) {
  return (value) => {
    const after = parseDuration(value);
    return after >= parseDuration('10m') && after <= parseDuration('24h')
      ? ''
      : `must be from 10m to 24h: a machine needs some minutes to join, and a group whose nodes ${what} should not wait for more than a day`;
  };
}

/** How the nodes of a group that stay down are replaced, in words. */
export function repairText(spec) {
  const repair = spec?.repair || {};
  if (repair.enabled === false) return 'off';
  return `after ${repair.after || REPAIR_AFTER}; again ${
    repair.retry_after || RETRY_AFTER
  } after a replacement that failed`;
}

/** What the group does when its nodes do not join, in words. */
export function joinText(spec) {
  const join = spec?.join || {};
  const failures = join.max_failures || MAX_FAILURES;
  const after = join.retry_after || RETRY_AFTER;
  return `stops after ${failures} in a row; tries one again each ${after}`;
}

/**
 * The spec schema of node groups for the editor. The schema of the kind
 * allows a min and a max of 0, as groups with a 0 may be stored; a rule of
 * the kind refuses a new one. Here the schema says so while one types.
 * stored is the spec of the object that is edited.
 */
export function nodeGroupSpecSchema(schema, stored) {
  if (!schema?.properties) return schema;
  const properties = fromOne(schema.properties, stored);
  for (const [name, what] of Object.entries(RETRY_BLOCKS)) {
    const block = properties[name]?.properties;
    if (!block?.retry_after) continue;
    properties[name] = {
      ...properties[name],
      properties: {
        ...block,
        retry_after: {
          ...block.retry_after,
          problem: retryAfterProblem(what),
        },
      },
    };
  }
  const window = properties.schedule?.additionalProperties;
  if (window?.properties) {
    const windowSchema = (w) => ({
      ...window,
      properties: fromOne(window.properties, w),
    });
    properties.schedule = {
      ...properties.schedule,
      properties: Object.fromEntries(
        Object.entries(stored?.schedule || {}).map(([name, w]) => [
          name,
          windowSchema(w),
        ])
      ),
      additionalProperties: windowSchema(null),
    };
  }
  return { ...schema, properties };
}

/** What the scale fields of a node group mean, for its editor. */
export const NODE_GROUP_HINTS = [
  {
    field: 'min',
    text: 'The fewest nodes, at least 1 (the default): one node always shows what the machines of the group are. Static nodes that stand by count for it.',
  },
  {
    field: 'max',
    text: 'The most nodes that the provider makes, at least 1. Static nodes do not count.',
  },
  {
    field: 'replicas',
    text: 'The nodes of the provider. With enforce the autoscaler sets it; it can be below min by the static nodes that stand by.',
  },
  {
    field: 'headroom_nodes',
    text: 'Nodes that stand ready without work. When work takes one, the next is bought, up to max.',
  },
  {
    field: 'headroom_percent',
    text: 'Share of the capacity that stays free, on any of the nodes. With headroom_nodes both have to be there.',
  },
  {
    field: 'repair.retry_after',
    text: 'When half or more of the nodes are down and a replacement fails: the time until the next one takes its place, from 10m to 24h, 1h when it is left out.',
  },
  {
    field: 'join.retry_after',
    text: 'After join.max_failures nodes in a row that did not join: the time from the last one until one more is tried, from 10m to 24h, 1h when it is left out. When it joins, the group gets the rest.',
  },
  {
    field: 'schedule',
    text: 'Windows by name: start (cron, UTC) with end (cron) or duration, and min, max, headroom_nodes or headroom_percent. While a window is active its headroom takes the place of that of the group, also a smaller one.',
  },
];

/** The windows of the schedule of a node group, as rows. */
export function scheduleWindows(spec) {
  return Object.entries(spec?.schedule || {})
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([name, w]) => ({
      name,
      start: w.start,
      until: w.end ? `until ${w.end}` : `for ${w.duration}`,
      min: atLeastOne(w.min, '–'),
      max: atLeastOne(w.max, '–'),
      headroomNodes: w.headroom_nodes ?? '–',
      headroomPercent:
        w.headroom_percent === undefined ? '–' : `${w.headroom_percent} %`,
    }));
}

/** The names of the groups that a node stands by for, by its meta. */
export function standbyGroups(meta) {
  const names = String(meta?.[META.standby] || '')
    .split(',')
    .map((name) => name.trim())
    .filter(Boolean);
  return [...new Set(names)];
}

/**
 * Why a node does not stand by for a group now, '' when it does. node is
 * { pool, datacenter, ready, meta }, spec the spec of the group.
 */
export function standbyProblem(node, spec) {
  if (node.meta?.[META.group]) return 'a provider made this node';
  if (node.pool !== spec.pool || node.datacenter !== spec.datacenter)
    return `the group is in pool ${spec.pool}, datacenter ${spec.datacenter}`;
  if (!node.ready) return 'the node is not ready and eligible';
  return '';
}

function stubReady(n) {
  return (
    n.Status === 'ready' && n.SchedulingEligibility === 'eligible' && !n.Drain
  );
}

// A node with a broken driver or device does not stand ready.
function stubSound(n) {
  return (
    Object.values(n.Drivers || {}).every((d) => !d?.Detected || d.Healthy) &&
    list(n.NodeResources?.Devices).every((d) =>
      list(d.Instances).every((i) => i.Healthy)
    )
  );
}

function listNodes(token, filter) {
  return apiRequest(token, '/v1/nodes', {
    params: { filter, resources: 'true' },
  }).then(({ body }) => list(body));
}

// How many IDs one request names, which bounds its length.
const IDS_PER_REQUEST = 200;

// The IDs of those of the nodes that have work: an allocation that has not
// ended, of a job that does not run on every node.
async function nodesWithWork(token, ids) {
  const requests = [];
  for (let i = 0; i < ids.length; i += IDS_PER_REQUEST) {
    const some = ids.slice(i, i + IDS_PER_REQUEST).join('|');
    requests.push(
      apiRequest(token, '/v1/allocations', {
        params: {
          namespace: '*',
          filter: `ClientStatus matches "^(pending|running|unknown)$" and NodeID matches "^(${some})$"`,
        },
      })
    );
  }
  const busy = new Set();
  for (const { body } of await Promise.all(requests)) {
    for (const a of list(body)) {
      if (a.JobType !== 'system' && a.JobType !== 'sysbatch')
        busy.add(a.NodeID);
    }
  }
  return busy;
}

/**
 * The standby of a node group as the token can see it, from the node list
 * and the allocations:
 *
 *   statics: [{ id, name, idle }] the static nodes that count for the group,
 *            idle when one stands ready without work
 *   ready:   how many nodes stand ready without work, null when the group
 *            asks for none
 *
 * Throws an ApiError: 403 when the token can't read nodes. A token that
 * reads the jobs of some namespaces only sees too little work: ready is the
 * most it can be then.
 */
export async function loadStandby(token, object) {
  const spec = object.Spec || {};
  const name = object.Name;
  const pattern = name.replace(/[.]/g, '\\.');
  const wantsNodes =
    spec.headroom_nodes > 0 ||
    Object.values(spec.schedule || {}).some((w) => w.headroom_nodes > 0);
  const [named, made] = await Promise.all([
    listNodes(
      token,
      `Meta["${META.standby}"] matches \`(^|,)\\s*${pattern}\\s*(,|$)\` and Meta["${META.group}"] is empty`
    ),
    wantsNodes ? listNodes(token, `Meta["${META.group}"] == "${name}"`) : [],
  ]);
  const statics = named.filter(
    (n) =>
      stubReady(n) &&
      n.NodePool === spec.pool &&
      n.Datacenter === spec.datacenter
  );
  const own = new Set(list(object.Status?.nodes).map((n) => n.node));
  const sound = [
    ...statics,
    ...made.filter((n) => own.has(n.ID) && stubReady(n)),
  ].filter(stubSound);
  const busy = wantsNodes
    ? await nodesWithWork(
        token,
        sound.map((n) => n.ID)
      )
    : new Set();
  const idle = new Set(
    wantsNodes ? sound.map((n) => n.ID).filter((id) => !busy.has(id)) : []
  );
  return {
    statics: statics.map((n) => ({
      id: n.ID,
      name: n.Name,
      idle: idle.has(n.ID),
    })),
    ready: wantsNodes ? idle.size : null,
  };
}
