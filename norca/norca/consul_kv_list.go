// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/nats-io/nats.go/jetstream"
)

// The built-in Consul KV of Norca as the servers read it: the keys of a key
// space (a namespace and a Variables path) in the bucket of the system bus
// or in Variables, for GET /v1/consul-kv and for the kv-entry resources of
// the releases (release_kv.go).

// List reads the keys with a prefix of the built-in Consul KV from the
// backend of the request (auto: as the clients resolve it). It needs the
// Variables list capability on the prefix and leaves out the keys the token
// may not read. The bucket of the bus is read by the leader, as ConsulKV.Get
// reads it, unless the request allows a stale answer.
func (k *ConsulKV) List(args *structs.ConsulKVListRequest, reply *structs.ConsulKVListResponse) error {
	authErr := k.srv.Authenticate(k.ctx, args)
	if done, err := k.srv.forward(structs.ConsulKVListRPCMethod, args, args, reply); done {
		return err
	}
	k.srv.MeasureRPCRate("consul_kv", structs.RateMetricList, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "consul_kv", "list"}, time.Now())

	namespace := args.RequestNamespace()
	if namespace == structs.AllNamespacesSentinel {
		return consulKVBadRequest("the keys of the Consul KV are read in one namespace")
	}
	backend, err := k.srv.consulKVBackend(args.Backend)
	if err != nil {
		return err
	}
	path := structs.ReleaseKVPath(args.Path)
	aclObj, err := k.srv.ResolveACL(args)
	if err != nil {
		return err
	}
	if !consulKVAllowed(aclObj, namespace, path, acl.VariablesCapabilityList, args.Prefix) {
		return structs.ErrPermissionDenied
	}

	var entries []*structs.ConsulKVListEntry
	var index uint64
	switch backend {
	case structs.ReleaseKVBackendBus:
		entries, index, err = k.srv.consulKVListBus(namespace, path, args.Prefix)
	default:
		var snap *state.StateSnapshot
		if snap, err = k.srv.State().Snapshot(); err != nil {
			return err
		}
		entries, index, err = k.srv.consulKVListVariables(snap, namespace, path, args.Prefix)
	}
	if err != nil {
		return err
	}
	reply.Entries = slices.DeleteFunc(entries, func(e *structs.ConsulKVListEntry) bool {
		return !consulKVAllowed(aclObj, namespace, path, acl.VariablesCapabilityRead, e.Key)
	})
	slices.SortFunc(reply.Entries, func(a, b *structs.ConsulKVListEntry) int { return strings.Compare(a.Key, b.Key) })
	reply.Backend, reply.Path = backend, path
	reply.Index = index
	reply.KnownLeader = true
	return nil
}

// consulKVBackend resolves the backend of the built-in Consul KV a request
// or a key of a release names: bus and variables are themselves; auto (or
// empty) is bus when the servers run a system bus and variables otherwise,
// as the backend auto of the clients resolves it (the clients learn from
// the heartbeat whether a server of the region runs a bus). An external NATS
// and a disabled KV are refused.
func (s *Server) consulKVBackend(requested string) (string, error) {
	switch requested {
	case structs.ReleaseKVBackendBus, structs.ReleaseKVBackendVariables:
		return requested, nil
	case "", structs.ReleaseKVBackendAuto:
		if s.serversRunBus() {
			return structs.ReleaseKVBackendBus, nil
		}
		return structs.ReleaseKVBackendVariables, nil
	}
	return "", consulKVBadRequest(fmt.Sprintf(
		"the backend of the Consul KV is bus, variables or auto, not %q: an external NATS is not read by the servers", requested))
}

// serversRunBus reports whether the servers of the region run a system bus:
// this one, or one of its peers that advertises the address of a bus to the
// clients.
func (s *Server) serversRunBus() bool {
	if s.bus != nil {
		return true
	}
	s.peerLock.RLock()
	defer s.peerLock.RUnlock()
	for _, p := range s.localPeers {
		if p != nil && p.BusAddr != "" {
			return true
		}
	}
	return false
}

// consulKVListBus reads the keys with prefix under path in namespace from
// the bucket of the bus, their values opened, and the blocking index of the
// result.
func (s *Server) consulKVListBus(namespace, path, prefix string) ([]*structs.ConsulKVListEntry, uint64, error) {
	kv, err := s.consulKVHandle()
	if err != nil {
		return nil, 0, err
	}
	scope := consulkv.ScopePrefix(namespace, path)
	found, index, err := consulkv.Get(s.shutdownCtx, kv, scope, prefix, true, 0, 0)
	if err != nil {
		return nil, 0, consulKVError(err)
	}
	out := make([]*structs.ConsulKVListEntry, 0, len(found))
	for _, e := range found {
		value, _, err := s.encrypter.openConsulKV(scope+consulkv.EncodeKey(e.Key), e.Value)
		if err != nil {
			return nil, 0, fmt.Errorf("key %q: %w", e.Key, err)
		}
		out = append(out, &structs.ConsulKVListEntry{Key: e.Key, Value: value, ModifyIndex: e.Revision})
	}
	return out, index, nil
}

// consulKVListVariables reads the keys with prefix under path in namespace
// from Variables, and the index of the Variables table. A Variable below
// path that is not a key of the KV (its path does not decode, or its items
// are not those of a key) is left out.
func (s *Server) consulKVListVariables(snap *state.StateSnapshot, namespace, path, prefix string) ([]*structs.ConsulKVListEntry, uint64, error) {
	iter, err := snap.GetVariablesByNamespaceAndPrefix(nil, namespace, path+"/"+consulkv.EncodeVariablesKey(prefix, true))
	if err != nil {
		return nil, 0, err
	}
	var out []*structs.ConsulKVListEntry
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		v := raw.(*structs.VariableEncrypted)
		key, err := consulkv.DecodeVariablesKey(strings.TrimPrefix(v.Path, path+"/"))
		if err != nil || !strings.HasPrefix(key, prefix) {
			continue
		}
		value, flags, err := s.consulKVVariableValue(v)
		if errors.Is(err, errNotAKey) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		out = append(out, &structs.ConsulKVListEntry{Key: key, Value: value, Flags: flags, ModifyIndex: v.ModifyIndex})
	}
	index, err := snap.Index(state.TableVariables)
	if err != nil {
		return nil, 0, err
	}
	return out, index, nil
}

// errNotAKey is the error of a Variable whose items are not those of a key
// of the Consul KV.
var errNotAKey = errors.New("the Variable is not a key of the Consul KV")

// consulKVVariableValue returns the value and the flags of the Variable of a
// key of the KV (variables backend). An error never holds the value.
func (s *Server) consulKVVariableValue(v *structs.VariableEncrypted) ([]byte, uint64, error) {
	plain, err := s.encrypter.Decrypt(v.Data, v.KeyID)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to decrypt the Variable %q: %w", v.Path, err)
	}
	items := map[string]string{}
	if err := json.Unmarshal(plain, &items); err != nil {
		return nil, 0, fmt.Errorf("the Variable %q: %w", v.Path, errNotAKey)
	}
	value, flags, err := consulkv.DecodeVariableItems(items)
	if err != nil {
		return nil, 0, fmt.Errorf("the Variable %q: %w", v.Path, errNotAKey)
	}
	return value, flags, nil
}

// consulKVBusEntry is a key of the bucket of the bus as the servers read it:
// its value opened, its revision and the root key it is sealed with ("" for
// a value stored in clear).
type consulKVBusEntry struct {
	value    []byte
	revision uint64
	keyID    string
}

// consulKVLookup reads one key under path in namespace from the bucket of
// the bus; nil when it does not exist.
func (s *Server) consulKVLookup(namespace, path, key string) (*consulKVBusEntry, error) {
	kv, err := s.consulKVHandle()
	if err != nil {
		return nil, err
	}
	natsKey, err := consulkv.NATSKey(kv, consulkv.ScopePrefix(namespace, path), key)
	if err != nil {
		return nil, consulKVError(err)
	}
	ctx, cancel := context.WithTimeout(s.shutdownCtx, consulkv.Timeout)
	defer cancel()
	e, err := kv.Get(ctx, natsKey)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, consulKVError(err)
	}
	value, keyID, err := s.encrypter.openConsulKV(natsKey, e.Value())
	if err != nil {
		return nil, fmt.Errorf("key %q: %w", key, err)
	}
	return &consulKVBusEntry{value: value, revision: e.Revision(), keyID: keyID}, nil
}

// consulKVVariablePath is the Variables path of a key under path, as the
// variables backend of the clients names it.
func consulKVVariablePath(path, key string) string {
	return path + "/" + consulkv.EncodeVariablesKey(key, false)
}
