/**
 * SPDX-FileCopyrightText: 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

// The ACL objects are global: the authoritative region owns them and every
// region holds the same copies. The signed-in token, its policies and roles
// (what the abilities and utils/norca-acl read) and the auth methods of the
// sign-in page are the same in every region.
export const GLOBAL_MODEL_TYPES = Object.freeze([
  'token',
  'policy',
  'role',
  'auth-method',
]);

// The store's data of a record as a JSON:API resource for store.push: the
// attributes as the cache holds them (already deserialized) and the IDs of
// its relationships.
export function recordResource(record) {
  const type = record.constructor.modelName;
  const attributes = {};
  record.eachAttribute((name) => {
    attributes[name] = record[name];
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

// Drops the data of the region that was active, for a region switch, and
// keeps the global ACL records.
//
// The store is emptied with unloadAll(), the one way that also tears down
// the relationship graph of the region's records cleanly (unloading type by
// type trips over relationships between already unloaded records). Right
// after it, in the same synchronous step, the ACL records are pushed back
// from their snapshot and the token service is pointed at the new records.
// Nothing renders in between, so the capability checks never see a token
// without its policies, and no request is needed: the objects are global.
export function unloadRegionData(store, token) {
  const resources = [];
  for (const type of GLOBAL_MODEL_TYPES) {
    for (const record of store.peekAll(type).slice()) {
      if (record.id && !record.isNew && !record.isDeleted) {
        resources.push(recordResource(record));
      }
    }
  }
  // Only what the token service holds is pointed at the new records; a
  // missing token (anonymous, or ACLs off) stays as it is.
  const selfTokenId = token.selfToken?.id;
  const policies = token.selfTokenPolicies;
  const policyIds = policies
    ? policies
        .slice()
        .map((policy) => policy?.id)
        .filter(Boolean)
    : null;

  store.unloadAll();
  if (resources.length) store.push({ data: resources });

  token.keepACLRecords(
    selfTokenId ? store.peekRecord('token', selfTokenId) : undefined,
    policyIds
      ? policyIds.map((id) => store.peekRecord('policy', id)).filter(Boolean)
      : undefined
  );
}
