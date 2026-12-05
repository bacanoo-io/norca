/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

// The store's data of a record as a JSON:API resource for store.push: the
// saved attributes as the cache holds them (already deserialized; an
// unsaved edit is not taken over as the server's value) and the IDs of its
// relationships.
export function recordResource(record) {
  const type = record.constructor.modelName;
  const changed = record.changedAttributes();
  const attributes = {};
  record.eachAttribute((name) => {
    attributes[name] = name in changed ? changed[name][0] : record[name];
  });
  const relationships = {};
  record.eachRelationship((name, meta) => {
    if (meta.kind === 'hasMany') {
      relationships[name] = {
        data: record
          .hasMany(name)
          .ids()
          .map((id) => ({ type: meta.type, id })),
      };
    } else {
      const id = record.belongsTo(name).id();
      relationships[name] = { data: id ? { type: meta.type, id } : null };
    }
  });
  return { id: record.id, type, attributes, relationships };
}

function live(record) {
  return Boolean(
    record &&
      record.id &&
      !record.isDestroyed &&
      !record.isDestroying &&
      !record.isNew &&
      !record.isDeleted
  );
}

// What the capability checks read: the signed-in token, its roles and the
// policies the token service holds (the token's and its roles'; the
// anonymous policy without a token).
function selfTokenClosure(store, token) {
  const records = [];
  const selfToken = token.selfToken;
  if (live(selfToken)) {
    records.push(selfToken);
    for (const id of selfToken.hasMany('roles').ids()) {
      const role = store.peekRecord('role', id);
      if (live(role)) records.push(role);
    }
  }
  for (const policy of (token.selfTokenPolicies || []).slice()) {
    if (live(policy)) records.push(policy);
  }
  return [...new Set(records)];
}

// Drops the data of the region that was active, for a region switch.
//
// The store is emptied with unloadAll(), the one way that also tears down
// the relationship graph of the region's records cleanly (unloading type by
// type trips over relationships between already unloaded records). Right
// after it, in the same synchronous step, the signed-in token, its roles
// and its policies are pushed back from their snapshot and the token
// service is pointed at the new records, so nothing renders with a token
// without policies. These records came from the region left: the caller
// then has them fetched from the new region (token.revalidateSelfToken),
// which replaces them, drops a token the new region does not know (a local
// token of another region) and unloads what was deleted meanwhile. Every
// other token, policy, role and auth method goes with the region's data:
// the pages that list them fetch them again.
export function unloadRegionData(store, token) {
  const resources = selfTokenClosure(store, token).map(recordResource);
  const selfTokenId = live(token.selfToken) ? token.selfToken.id : undefined;
  const held = token.selfTokenPolicies;
  const policyIds = held
    ? held
        .slice()
        .filter(live)
        .map((policy) => policy.id)
    : undefined;

  store.unloadAll();
  const pushed = resources.length ? store.push({ data: resources }) : [];

  // A record that is not there is "not restored" (undefined), never null:
  // a null token would send the user to the sign-in page.
  token.keepACLRecords(
    (selfTokenId && store.peekRecord('token', selfTokenId)) || undefined,
    policyIds
      ? policyIds.map((id) => store.peekRecord('policy', id)).filter(Boolean)
      : undefined,
    [].concat(pushed)
  );
}
