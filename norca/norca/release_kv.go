// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The kv-entry resources of a release: keys of the built-in Consul KV of
// Norca (structs.ReleaseKVEntry). A key is written through the store the
// backend of its key space names, as the Consul-compatible API of the
// clients writes it: on the bus backend through the ConsulKV endpoint (the
// value sealed with the keyring, the notice of the bus and the ConsulKV
// event published), on the variables backend through the Variables
// endpoint (the Variable "<path>/<encoded key>" with the items value or
// value_base64 and flags, and its Variables events). Both writes and
// deletions are check-and-set against what the release read, and the token
// of the caller is checked by the endpoints with the Variables rules of the
// key (consulkv.ACLPath): write to write it, destroy to delete it.
//
// The backend auto resolves as the clients resolve it (consulKVBackend) and
// is not part of the identity of a key; a key whose resolved backend changes
// while the release owns it is refused, so that the release never loses a
// key in the other store. The value of a key never goes into an error, a
// plan or an event: the status records a keyed hash of it, and a revision,
// which holds it, is shown only to a reader that may read every key.

// prepareKVEntry fills in the namespace (the release namespace when empty),
// the Variables path (consul/kv when empty, without slashes at its ends) and
// the backend (auto when empty) of a key, and checks the limits of its
// resolved backend.
func (m *releaseManager) prepareKVEntry(e *structs.ReleaseKVEntry, namespace string) error {
	if e.Namespace == "" {
		e.Namespace = namespace
	}
	e.Path = e.KVPath()
	e.Backend = e.BackendName()
	backend, err := m.srv.consulKVBackend(e.Backend)
	if err != nil {
		return err
	}
	return kvEntryLimitError(e, backend)
}

// kvEntryLimitError checks a key against the limits of its resolved backend:
// on the bus 512 KiB and no flags; in Variables a Variables path of at most
// 128 characters and a Variable of at most 64 KiB (the store would answer
// an internal error above it). It never holds the value.
func kvEntryLimitError(e *structs.ReleaseKVEntry, backend string) error {
	switch backend {
	case structs.ReleaseKVBackendBus:
		if len(e.Value) > structs.ReleaseKVMaxBusValue {
			return fmt.Errorf("the value of the key %q has %d bytes; the bus backend of the Consul KV takes at most %d",
				e.Key, len(e.Value), structs.ReleaseKVMaxBusValue)
		}
		if e.Flags != 0 {
			return fmt.Errorf("the key %q has flags, which the bus backend of the Consul KV does not keep", e.Key)
		}
	case structs.ReleaseKVBackendVariables:
		path := consulKVVariablePath(e.KVPath(), e.Key)
		if len(path) > structs.ReleaseKVMaxVariablePath {
			return fmt.Errorf("the key %q is too long for the variables backend of the Consul KV: its Variables path %q has %d characters, at most %d are allowed",
				e.Key, path, len(path), structs.ReleaseKVMaxVariablePath)
		}
		size := structs.VariableItems(consulkv.EncodeVariableItems(e.Value, e.Flags)).Size()
		if size > structs.ReleaseKVMaxVariableSize {
			return fmt.Errorf("the value of the key %q is too large for the variables backend of the Consul KV: its Variable has %d bytes (a value that is no UTF-8 in base64), at most %d are allowed",
				e.Key, size, structs.ReleaseKVMaxVariableSize)
		}
	}
	return nil
}

// readKVEntry reads the live key of a reference into res and live; false
// when it does not exist. The bus backend keeps no create index: a key
// deleted and created again is not told apart (stillReleases).
func (m *releaseManager) readKVEntry(snap *state.StateSnapshot, ref *structs.ReleaseResourceRef, res *structs.ReleaseResource, live *liveResource) (bool, error) {
	if ref.KVEntry == nil {
		return false, fmt.Errorf("%s has no Variables path", ref)
	}
	path, key := ref.KVEntry.Path, ref.KVEntryKey()
	backend, err := m.srv.consulKVBackend(ref.KVEntry.Backend)
	if err != nil {
		return false, err
	}
	entry := &structs.ReleaseKVEntry{Namespace: ref.Namespace, Path: path, Key: key, Backend: ref.KVEntry.Backend}
	var keyID string
	switch backend {
	case structs.ReleaseKVBackendBus:
		found, err := m.srv.consulKVLookup(ref.Namespace, path, key)
		if err != nil || found == nil {
			return false, err
		}
		entry.Value, keyID = found.value, found.keyID
		live.modifyIndex = found.revision
	default:
		v, err := snap.GetVariable(nil, ref.Namespace, consulKVVariablePath(path, key))
		if err != nil || v == nil {
			return false, err
		}
		if entry.Value, entry.Flags, err = m.srv.consulKVVariableValue(v); err != nil {
			return false, err
		}
		keyID = v.KeyID
		live.modifyIndex, live.createIndex = v.ModifyIndex, v.CreateIndex
	}
	res.KVEntry = entry
	live.refHash, err = m.releaseKVEntryHash(snap, ref, keyID, entry)
	return err == nil, err
}

// releaseKVEntryHash is the hash of the value and the flags of a key that
// the status of a release records, keyed as releaseVariableHash is: a value
// of the KV may be a secret, and the status is read with the read right on
// the release alone. It is keyed with the root key the value is encrypted
// with, else the active one, and a recorded hash with its own key while
// the keyring has it, so that it does not depend on the backend.
func (m *releaseManager) releaseKVEntryHash(snap *state.StateSnapshot, ref *structs.ReleaseResourceRef, keyID string, e *structs.ReleaseKVEntry) (string, error) {
	if keyID == "" {
		meta, err := snap.GetActiveRootKeyMeta(nil)
		if err != nil {
			return "", err
		}
		if meta == nil {
			return "", fmt.Errorf("failed to hash %s: the keyring has not been initialized yet", ref)
		}
		keyID = meta.KeyID
	}
	data, err := json.Marshal(kvEntryContent(e))
	if err != nil {
		return "", err
	}
	return m.releaseKeyedHash(ref, keyID, "norca release kv entry hash v1", data)
}

// kvEntryContent is what the hash of a key covers: its value and its flags.
func kvEntryContent(e *structs.ReleaseKVEntry) any {
	return map[string]any{"value": e.Value, "flags": e.Flags}
}

// applyKVEntry writes a key through the endpoint of its resolved backend,
// with the token of the caller; with index set only when its modify index
// (the revision on the bus) is still *index, 0 meaning that it must not
// exist. A refused check is errReleaseResourceChanged.
func (op *releaseOp) applyKVEntry(e *structs.ReleaseKVEntry, index *uint64) (*applyResult, error) {
	out := &applyResult{}
	backend, err := op.m.srv.consulKVBackend(e.BackendName())
	if err != nil {
		return out, err
	}
	if err := kvEntryLimitError(e, backend); err != nil {
		return out, err
	}
	srv := op.m.srv
	path := e.KVPath()
	if backend == structs.ReleaseKVBackendBus {
		var reply structs.ConsulKVWriteResponse
		err := srv.RPC(structs.ConsulKVPutRPCMethod, &structs.ConsulKVPutRequest{
			Key: e.Key, Value: e.Value, CAS: index, Path: path, WriteRequest: op.writeRequest(e.Namespace),
		}, &reply)
		if err == nil && !reply.Ok {
			err = fmt.Errorf("the key %q (path %q, namespace %q) %w", e.Key, path, e.Namespace, errReleaseResourceChanged)
		}
		return out, err
	}
	v := &structs.VariableDecrypted{
		VariableMetadata: structs.VariableMetadata{Namespace: e.Namespace, Path: consulKVVariablePath(path, e.Key)},
		Items:            structs.VariableItems(consulkv.EncodeVariableItems(e.Value, e.Flags)),
	}
	varOp := structs.VarOpSet
	if index != nil {
		varOp, v.ModifyIndex = structs.VarOpCAS, *index
	}
	var reply structs.VariablesApplyResponse
	err = srv.RPC(structs.VariablesApplyRPCMethod, &structs.VariablesApplyRequest{
		Op: varOp, Var: v, WriteRequest: op.writeRequest(e.Namespace),
	}, &reply)
	switch {
	case err != nil:
	case reply.Error != nil:
		err = reply.Error
	case reply.IsConflict():
		err = fmt.Errorf("the key %q (path %q, namespace %q) %w", e.Key, path, e.Namespace, errReleaseResourceChanged)
	case reply.Output != nil:
		out.index = reply.Output.ModifyIndex
	}
	return out, err
}

// deleteKVEntry deletes a key through the endpoint of its resolved backend,
// with the token of the caller; with index set only when its modify index
// is still *index. A missing key is no error.
func (op *releaseOp) deleteKVEntry(ref *structs.ReleaseResourceRef, index *uint64) error {
	if ref.KVEntry == nil {
		return fmt.Errorf("%s has no Variables path", ref)
	}
	backend, err := op.m.srv.consulKVBackend(ref.KVEntry.Backend)
	if err != nil {
		return err
	}
	srv := op.m.srv
	path, key := ref.KVEntry.Path, ref.KVEntryKey()
	if backend == structs.ReleaseKVBackendBus {
		var reply structs.ConsulKVWriteResponse
		err := srv.RPC(structs.ConsulKVDeleteRPCMethod, &structs.ConsulKVDeleteRequest{
			Key: key, CAS: index, Path: path, WriteRequest: op.writeRequest(ref.Namespace),
		}, &reply)
		if err == nil && !reply.Ok {
			err = fmt.Errorf("the key %q (path %q, namespace %q) %w", key, path, ref.Namespace, errReleaseResourceChanged)
		}
		return err
	}
	v := &structs.VariableDecrypted{VariableMetadata: structs.VariableMetadata{
		Namespace: ref.Namespace, Path: consulKVVariablePath(path, key),
	}}
	varOp := structs.VarOpDelete
	if index != nil {
		varOp, v.ModifyIndex = structs.VarOpDeleteCAS, *index
	}
	var reply structs.VariablesApplyResponse
	err = srv.RPC(structs.VariablesApplyRPCMethod, &structs.VariablesApplyRequest{
		Op: varOp, Var: v, WriteRequest: op.writeRequest(ref.Namespace),
	}, &reply)
	switch {
	case err != nil:
	case reply.Error != nil:
		err = reply.Error
	case reply.IsConflict():
		err = fmt.Errorf("the key %q (path %q, namespace %q) %w", key, path, ref.Namespace, errReleaseResourceChanged)
	}
	return err
}

// allowKVEntry reports whether aclObj may write (and read, which comparing
// and adopting need) a key, or with write false read it: the Variables rules
// of the key in its namespace, as the Consul-compatible API applies them.
func allowKVEntry(aclObj *acl.ACL, e *structs.ReleaseKVEntry, write bool) bool {
	path := consulkv.ACLPath(e.KVPath(), e.Key)
	if !aclObj.AllowVariableOperation(e.Namespace, path, acl.VariablesCapabilityRead, nil) {
		return false
	}
	return !write || aclObj.AllowVariableOperation(e.Namespace, path, acl.VariablesCapabilityWrite, nil)
}

// checkKVEntries refuses what would make a key of the Consul KV the object
// of two resources, or lose it:
//   - a key on the variables backend whose Variable is a variable resource
//     of a release (this one included) or of the request, and a variable
//     resource whose Variable is a key on the variables backend that a
//     release owns or the request names: two kinds never own one object;
//   - a key the release owns whose resolved backend is no longer the one it
//     was written to: the release would write it to the other store and
//     leave the old one behind.
//
// Only resources the caller may read or write are checked, so that a
// refusal tells nothing about the others; the apply refuses those anyway.
func (m *releaseManager) checkKVEntries(snap *state.StateSnapshot, aclObj *acl.ACL, rel *structs.Release,
	resources []*structs.ReleaseResource) error {

	var kvs, vars []*structs.ReleaseResource
	for _, res := range resources {
		if !allowReleaseResourceRead(aclObj, res) && !allowReleaseResourceApply(aclObj, res) {
			continue
		}
		switch res.Type {
		case structs.ReleaseResourceKVEntry:
			kvs = append(kvs, res)
		case structs.ReleaseResourceVariable:
			vars = append(vars, res)
		}
	}
	if len(kvs) == 0 && len(vars) == 0 {
		return nil
	}

	previous := map[string]*structs.ReleaseResourceRef{}
	if rel != nil {
		for _, ref := range rel.Status.Resources {
			if ref != nil {
				previous[ref.Key()] = ref
			}
		}
	}
	// The Variables of the keys kept in Variables, by "namespace/path":
	// those of the request and those the releases own.
	kvVariables := map[string]string{}
	requestVariables := map[string]bool{}
	for _, res := range resources {
		if res.Type == structs.ReleaseResourceVariable {
			requestVariables[res.Variable.Namespace+"/"+res.Variable.Path] = true
		}
	}

	var errs []string
	for _, res := range kvs {
		e := res.KVEntry
		backend, err := m.srv.consulKVBackend(e.BackendName())
		if err != nil {
			return err
		}
		ref := res.Ref()
		if prev := previous[ref.Key()]; prev != nil && prev.KVEntry != nil {
			was, err := m.srv.consulKVBackend(prev.KVEntry.Backend)
			if err != nil {
				return err
			}
			if was != backend {
				errs = append(errs, fmt.Sprintf("%s is kept by the %s backend, the release now writes it to the %s backend: "+
					"take the key out of the release first (which deletes it), or move the keys and keep the backend", ref, was, backend))
			}
		}
		if backend != structs.ReleaseKVBackendVariables {
			continue
		}
		path := consulKVVariablePath(e.KVPath(), e.Key)
		kvVariables[e.Namespace+"/"+path] = ref.String()
		if requestVariables[e.Namespace+"/"+path] {
			errs = append(errs, fmt.Sprintf("%s is kept in the Variable %q, which the release also names as a variable", ref, path))
		}
		variableRef := &structs.ReleaseResourceRef{Type: structs.ReleaseResourceVariable, Namespace: e.Namespace, Name: path}
		owner, err := otherReleaseOwner(snap, variableRef.Key(), "")
		if err != nil {
			return err
		}
		if owner != "" {
			errs = append(errs, fmt.Sprintf("%s is kept in the Variable %q, which release %q owns as a variable", ref, path, owner))
		}
	}

	if len(vars) > 0 {
		owned, err := kvVariablesOwned(m.srv, snap)
		if err != nil {
			return err
		}
		for _, res := range vars {
			key := res.Variable.Namespace + "/" + res.Variable.Path
			if kv, ok := kvVariables[key]; ok {
				errs = append(errs, fmt.Sprintf("the variable %q (namespace %q) is the Variable of %s of the release",
					res.Variable.Path, res.Variable.Namespace, kv))
			}
			if owner, ok := owned[key]; ok {
				errs = append(errs, fmt.Sprintf("the variable %q (namespace %q) is the Variable of a key of the Consul KV that release %q owns",
					res.Variable.Path, res.Variable.Namespace, owner))
			}
		}
	}
	if len(errs) > 0 {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "a key of the Consul KV and its Variable can't both be resources: %s",
			strings.Join(errs, "; "))
	}
	return nil
}

// kvVariablesOwned returns the Variables of the keys on the variables
// backend that releases own, by "namespace/path", with their release.
func kvVariablesOwned(srv *Server, snap *state.StateSnapshot) (map[string]string, error) {
	iter, err := snap.CustomObjects(nil, structs.ReleaseObjectGroup, structs.ReleaseKind, structs.AllNamespacesSentinel, state.SortDefault)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		rel, err := structs.ReleaseFromObject(raw.(*structs.CustomObject))
		if err != nil {
			continue
		}
		for _, ref := range rel.Status.Resources {
			if ref == nil || ref.Type != structs.ReleaseResourceKVEntry || ref.KVEntry == nil {
				continue
			}
			backend, err := srv.consulKVBackend(ref.KVEntry.Backend)
			if err != nil || backend != structs.ReleaseKVBackendVariables {
				continue
			}
			out[ref.Namespace+"/"+consulKVVariablePath(ref.KVEntry.Path, ref.KVEntryKey())] = rel.Namespace + "/" + rel.Name
		}
	}
	return out, nil
}
