// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// kvBackends are the backends the kv-entry kind is tested on: a server with
// a system bus, where auto is the bus, and one without, where auto is
// Variables.
var kvBackends = []string{structs.ReleaseKVBackendBus, structs.ReleaseKVBackendVariables}

// newKVReleaseTestClient starts a server with ACLs whose Consul KV resolves
// auto to backend, with the change cb of its configuration.
func newKVReleaseTestClient(t *testing.T, backend string, cb func(*Config)) (*releaseTestClient, func()) {
	t.Helper()
	c, cleanup := newReleaseTestClientConfig(t, func(cfg *Config) {
		if backend == structs.ReleaseKVBackendBus {
			enableBus(t)(cfg)
		}
		if cb != nil {
			cb(cfg)
		}
	})
	if backend == structs.ReleaseKVBackendBus {
		(&consulKVTest{t: t, srv: c.srv}).waitBucket(c.token)
	}
	return c, cleanup
}

// testKVEntry returns a key of the default key space of a release.
func testKVEntry(key, value string) *structs.ReleaseResource {
	return &structs.ReleaseResource{Type: structs.ReleaseResourceKVEntry,
		KVEntry: &structs.ReleaseKVEntry{Key: key, Value: []byte(value)}}
}

// kvApply applies the release name in the default namespace with the keys.
func (c *releaseTestClient) kvApply(token, name string, dryRun bool, resources ...*structs.ReleaseResource) (*structs.ReleaseApplyResponse, error) {
	return c.applyAs(token, "default", name, &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: name}, Resources: resources, DryRun: dryRun,
	})
}

// kvList reads the keys of the default key space through ConsulKV.List.
func (c *releaseTestClient) kvList(token, prefix, backend string) (*structs.ConsulKVListResponse, error) {
	var resp structs.ConsulKVListResponse
	err := msgpackrpc.CallWithCodec(c.codec, structs.ConsulKVListRPCMethod, &structs.ConsulKVListRequest{
		Prefix: prefix, Backend: backend,
		QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: token},
	}, &resp)
	return &resp, err
}

// kvValues returns the keys of the default key space by key, with their
// values.
func (c *releaseTestClient) kvValues() map[string]string {
	c.t.Helper()
	resp, err := c.kvList(c.token, "", "")
	must.NoError(c.t, err)
	out := map[string]string{}
	for _, e := range resp.Entries {
		out[e.Key] = string(e.Value)
	}
	return out
}

// kvSet writes a key by hand, as an application does through the
// Consul-compatible API of a client.
func (c *releaseTestClient) kvSet(backend, key, value string) {
	c.t.Helper()
	must.NoError(c.t, kvSetOn(c.srv, c.token, backend, key, value))
}

// kvSetOn writes a key of the default key space of srv by hand.
func kvSetOn(srv *Server, token, backend, key, value string) error {
	w := structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: token}
	if backend == structs.ReleaseKVBackendBus {
		var resp structs.ConsulKVWriteResponse
		return srv.RPC(structs.ConsulKVPutRPCMethod, &structs.ConsulKVPutRequest{Key: key, Value: []byte(value), WriteRequest: w}, &resp)
	}
	var resp structs.VariablesApplyResponse
	return srv.RPC(structs.VariablesApplyRPCMethod, &structs.VariablesApplyRequest{
		Op: structs.VarOpSet, WriteRequest: w,
		Var: &structs.VariableDecrypted{
			VariableMetadata: structs.VariableMetadata{Namespace: "default", Path: consulKVVariablePath(consulkv.DefaultPath, key)},
			Items:            consulkv.EncodeVariableItems([]byte(value), 0),
		},
	}, &resp)
}

// kvDrop deletes a key by hand.
func (c *releaseTestClient) kvDrop(backend, key string) {
	c.t.Helper()
	w := structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: c.token}
	if backend == structs.ReleaseKVBackendBus {
		var resp structs.ConsulKVWriteResponse
		must.NoError(c.t, c.srv.RPC(structs.ConsulKVDeleteRPCMethod, &structs.ConsulKVDeleteRequest{Key: key, WriteRequest: w}, &resp))
		return
	}
	var resp structs.VariablesApplyResponse
	must.NoError(c.t, c.srv.RPC(structs.VariablesApplyRPCMethod, &structs.VariablesApplyRequest{
		Op: structs.VarOpDelete, WriteRequest: w,
		Var: &structs.VariableDecrypted{VariableMetadata: structs.VariableMetadata{
			Namespace: "default", Path: consulKVVariablePath(consulkv.DefaultPath, key),
		}},
	}, &resp))
}

// kvSubscribe subscribes to the events of the writes of the keys on backend:
// the ConsulKV topic on the bus, the Variables topic in Variables.
func kvSubscribe(t *testing.T, srv *Server, backend string) *stream.Subscription {
	t.Helper()
	topic := structs.TopicVariables
	if backend == structs.ReleaseKVBackendBus {
		topic = structs.TopicConsulKV
	}
	broker, err := srv.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics: map[structs.Topic][]string{topic: {"*"}}, Namespace: "default",
	})
	must.NoError(t, err)
	t.Cleanup(sub.Unsubscribe)
	return sub
}

// nextKVEvent returns the next event of the subscription.
func nextKVEvent(t *testing.T, sub *stream.Subscription) structs.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		events, err := sub.Next(ctx)
		must.NoError(t, err)
		if len(events.Events) > 0 {
			return events.Events[0]
		}
	}
}

// refOf returns the reference of the release status named name.
func refOf(t *testing.T, rel *structs.Release, name string) *structs.ReleaseResourceRef {
	t.Helper()
	for _, ref := range rel.Status.Resources {
		if ref.Name == name {
			return ref
		}
	}
	t.Fatalf("no resource %q in the status of release %q", name, rel.Name)
	return nil
}

// A key of the Consul KV of a release, on both backends: planned, created,
// left as it is, updated, drift reported and healed, created only, taken out
// of the release and uninstalled, with the events of every write and the
// values never in a plan, a status or an event.
func TestRelease_KVEntry(t *testing.T) {
	ci.Parallel(t)
	for _, backend := range kvBackends {
		t.Run(backend, func(t *testing.T) {
			ci.Parallel(t)
			c, cleanup := newKVReleaseTestClient(t, backend, nil)
			defer cleanup()
			sub := kvSubscribe(t, c.srv, backend)
			const value = `{"db":"s3cret-host"}`
			name := "consul/kv/app/config.json"

			// The plan writes nothing.
			resp, err := c.kvApply(c.token, "kv", true, testKVEntry("app/config.json", value))
			must.NoError(t, err)
			must.Eq(t, map[string]string{"kv-entry " + name: structs.ReleaseChangeCreate}, changeActions(resp))
			must.MapEmpty(t, c.kvValues())

			resp, err = c.kvApply(c.token, "kv", false, testKVEntry("app/config.json", value))
			must.NoError(t, err)
			must.Eq(t, map[string]string{"kv-entry " + name: structs.ReleaseChangeCreate}, changeActions(resp))
			must.Eq(t, map[string]string{"app/config.json": value}, c.kvValues())

			rel := c.get("default", "kv")
			ref := refOf(t, rel, name)
			must.Eq(t, structs.ReleaseResourceKVEntry, ref.Type)
			must.Eq(t, "default", ref.Namespace)
			must.Eq(t, &structs.ReleaseKVEntryRef{Path: "consul/kv", Backend: structs.ReleaseKVBackendAuto}, ref.KVEntry)
			must.StrHasPrefix(t, "hmac-sha256:", ref.Hash)
			must.Positive(t, ref.ModifyIndex)
			raw, err := json.Marshal(rel)
			must.NoError(t, err)
			must.StrNotContains(t, string(raw), "s3cret")
			must.StrNotContains(t, string(raw), "czNjcmV0") // the value in base64, in part

			// The write publishes its event, without the value.
			ev := nextKVEvent(t, sub)
			evJSON, err := json.Marshal(ev)
			must.NoError(t, err)
			must.StrNotContains(t, string(evJSON), "s3cret")
			if backend == structs.ReleaseKVBackendBus {
				must.Eq(t, structs.TypeConsulKVKeySet, ev.Type)
				must.Eq(t, "app/config.json", ev.Key)
				must.Eq(t, "default", ev.Namespace)
				must.Eq(t, []string{"consul/kv"}, ev.FilterKeys)
				must.Eq(t, &structs.ConsulKVChange{Namespace: "default", Path: "consul/kv", Key: "app/config.json", Revision: ref.ModifyIndex},
					ev.Payload.(*structs.ConsulKVEvent).ConsulKV)
			} else {
				must.Eq(t, structs.TypeVariableUpserted, ev.Type)
				must.Eq(t, "consul/kv/app/config~2Ejson", ev.Key)
			}

			// Unchanged: not written again.
			resp, err = c.kvApply(c.token, "kv", false, testKVEntry("app/config.json", value))
			must.NoError(t, err)
			must.Eq(t, map[string]string{"kv-entry " + name: structs.ReleaseChangeUnchanged}, changeActions(resp))
			must.Eq(t, ref.ModifyIndex, refOf(t, c.get("default", "kv"), name).ModifyIndex)

			// Updated.
			resp, err = c.kvApply(c.token, "kv", true, testKVEntry("app/config.json", "v2"))
			must.NoError(t, err)
			must.Eq(t, map[string]string{"kv-entry " + name: structs.ReleaseChangeUpdate}, changeActions(resp))
			resp, err = c.kvApply(c.token, "kv", false, testKVEntry("app/config.json", "v2"))
			must.NoError(t, err)
			must.Eq(t, map[string]string{"kv-entry " + name: structs.ReleaseChangeUpdate}, changeActions(resp))
			must.Eq(t, map[string]string{"app/config.json": "v2"}, c.kvValues())
			nextKVEvent(t, sub)

			// Drift: a value changed by hand, a key deleted by hand; the next
			// apply heals both.
			must.SliceEmpty(t, c.drift("default", "kv").Resources)
			c.kvSet(backend, "app/config.json", "by-hand")
			drift := c.drift("default", "kv").Resources
			must.Len(t, 1, drift)
			must.Eq(t, "modified", drift[0].Reason)
			c.kvDrop(backend, "app/config.json")
			drift = c.drift("default", "kv").Resources
			must.Len(t, 1, drift)
			must.Eq(t, "missing", drift[0].Reason)
			_, err = c.kvApply(c.token, "kv", false, testKVEntry("app/config.json", "v2"))
			must.NoError(t, err)
			must.Eq(t, map[string]string{"app/config.json": "v2"}, c.kvValues())
			must.SliceEmpty(t, c.drift("default", "kv").Resources)

			// Created only: a key that exists keeps its value and becomes the
			// release's when it takes the key over; its changes and its
			// deletion are no drift.
			c.kvSet(backend, "feature/flag", "off")
			flag := testKVEntry("feature/flag", "on")
			flag.KVEntry.CreateOnly = true
			_, err = c.kvApply(c.token, "kv", false, testKVEntry("app/config.json", "v2"), flag)
			must.ErrorContains(t, err, "no release owns it")
			resp, err = c.applyAs(c.token, "default", "kv", &structs.ReleaseApplyRequest{
				Pack: &structs.ReleasePack{Name: "kv"}, TakeOwnership: true,
				Resources: []*structs.ReleaseResource{testKVEntry("app/config.json", "v2"), flag},
			})
			must.NoError(t, err)
			must.Eq(t, structs.ReleaseChangeUnchanged, changeActions(resp)["kv-entry consul/kv/feature/flag"])
			must.Eq(t, "off", c.kvValues()["feature/flag"])
			must.True(t, refOf(t, c.get("default", "kv"), "consul/kv/feature/flag").KVEntry.CreateOnly)
			c.kvSet(backend, "feature/flag", "changed")
			must.SliceEmpty(t, c.drift("default", "kv").Resources)
			c.kvDrop(backend, "feature/flag")
			must.SliceEmpty(t, c.drift("default", "kv").Resources)
			// Missing, it is created.
			_, err = c.kvApply(c.token, "kv", false, testKVEntry("app/config.json", "v2"), flag)
			must.NoError(t, err)
			must.Eq(t, "on", c.kvValues()["feature/flag"])

			// Taken out of the release, a key is deleted, a created-only one
			// too; the uninstall deletes the rest.
			resp, err = c.kvApply(c.token, "kv", false, testKVEntry("app/config.json", "v2"))
			must.NoError(t, err)
			must.Eq(t, structs.ReleaseChangeDelete, changeActions(resp)["kv-entry consul/kv/feature/flag"])
			must.Eq(t, map[string]string{"app/config.json": "v2"}, c.kvValues())
			_, err = c.uninstall("default", "kv", structs.ReleasePropagationBackground)
			must.NoError(t, err)
			must.MapEmpty(t, c.kvValues())
		})
	}
}

// The limits of the backends are refused before anything is written, with a
// message that names the key and never the value.
func TestRelease_KVEntryLimits(t *testing.T) {
	ci.Parallel(t)
	for _, backend := range kvBackends {
		t.Run(backend, func(t *testing.T) {
			ci.Parallel(t)
			c, cleanup := newKVReleaseTestClient(t, backend, nil)
			defer cleanup()

			entry := func(key string, mutate func(*structs.ReleaseKVEntry)) *structs.ReleaseResource {
				res := testKVEntry(key, "v")
				if mutate != nil {
					mutate(res.KVEntry)
				}
				return res
			}
			refused := func(res *structs.ReleaseResource, want string) {
				t.Helper()
				for _, dryRun := range []bool{true, false} {
					_, err := c.kvApply(c.token, "limits", dryRun, res)
					must.ErrorContains(t, err, want)
					must.StrNotContains(t, err.Error(), "SECRETVALUE")
				}
			}
			big := func(n int) func(*structs.ReleaseKVEntry) {
				return func(e *structs.ReleaseKVEntry) { e.Value = []byte("SECRETVALUE" + strings.Repeat("x", n)) }
			}

			refused(entry("/lead", nil), "starts with a slash")
			refused(entry("a/../b", nil), `".." segment`)
			refused(entry("a b", nil), "may hold letters")
			refused(entry("k", func(e *structs.ReleaseKVEntry) { e.Backend = "nats" }), "not an external NATS")
			refused(entry("k", func(e *structs.ReleaseKVEntry) { e.Backend = "disabled" }), "backend disabled")
			refused(entry("k", func(e *structs.ReleaseKVEntry) { e.Backend = "consul" }), "unknown backend")
			refused(entry("k", func(e *structs.ReleaseKVEntry) { e.Path = "bad path" }), "must be a Variables path")
			refused(entry("k", big(structs.ReleaseKVMaxBusValue)), "at most 524288")

			if backend == structs.ReleaseKVBackendBus {
				refused(entry("k", func(e *structs.ReleaseKVEntry) { e.Flags = 7 }), "does not keep")
				// The largest value of the bus fits.
				_, err := c.kvApply(c.token, "limits", false, entry("k", func(e *structs.ReleaseKVEntry) {
					e.Value = []byte(strings.Repeat("x", structs.ReleaseKVMaxBusValue))
				}))
				must.NoError(t, err)
				return
			}
			refused(entry("k", big(structs.ReleaseKVMaxVariableSize)), "too large for the variables backend")
			refused(entry(strings.Repeat("k", 120), nil), "too long for the variables backend")
			// Flags are kept in Variables.
			_, err := c.kvApply(c.token, "limits", false, entry("k", func(e *structs.ReleaseKVEntry) { e.Flags = 7 }))
			must.NoError(t, err)
			resp, err := c.kvList(c.token, "k", "")
			must.NoError(t, err)
			must.Len(t, 1, resp.Entries)
			must.Eq(t, uint64(7), resp.Entries[0].Flags)
		})
	}
}

// A key is written and deleted with check-and-set: a key that changed since
// the release read it is left as it is, and the operation fails.
func TestRelease_KVEntryCheckAndSet(t *testing.T) {
	ci.Parallel(t)
	for _, backend := range kvBackends {
		t.Run(backend, func(t *testing.T) {
			ci.Parallel(t)
			var armed atomic.Bool
			var srv *Server
			var token string
			raced := make(chan error, 1)
			c, cleanup := newKVReleaseTestClient(t, backend, func(cfg *Config) {
				cfg.releaseBeforeApply = func(_ string, ref *structs.ReleaseResourceRef) {
					if ref.Type == structs.ReleaseResourceKVEntry && armed.CompareAndSwap(true, false) {
						raced <- kvSetOn(srv, token, backend, ref.KVEntryKey(), "raced")
					}
				}
			})
			defer cleanup()
			srv, token = c.srv, c.token

			// Directly: a write and a deletion against a stale index.
			op, cancel, err := c.srv.releases.newOp(nil, c.token, "default", "cas", 0)
			must.NoError(t, err)
			defer cancel()
			res := testKVEntry("cas/key", "1")
			must.NoError(t, c.srv.releases.prepareKVEntry(res.KVEntry, "default"))
			var absent uint64
			_, err = op.applyResourceAt(res, &absent)
			must.NoError(t, err)
			_, err = op.applyResourceAt(testKVEntryPrepared(t, c, "cas/key", "2"), &absent)
			must.ErrorIs(t, err, errReleaseResourceChanged)
			snap, err := c.srv.State().Snapshot()
			must.NoError(t, err)
			live, err := c.srv.releases.readLive(snap, res.Ref())
			must.NoError(t, err)
			must.True(t, live.exists())
			stale := live.modifyIndex + 1000
			must.ErrorIs(t, op.deleteResourceAt(res.Ref(), &stale), errReleaseResourceChanged)
			must.Eq(t, "1", c.kvValues()["cas/key"])
			_, err = op.applyResourceAt(testKVEntryPrepared(t, c, "cas/key", "2"), &live.modifyIndex)
			must.NoError(t, err)
			must.Eq(t, "2", c.kvValues()["cas/key"])

			// Through a release: the key is written by hand between the read
			// and the write of the release.
			armed.Store(true)
			_, err = c.kvApply(c.token, "race", false, testKVEntry("race/key", "release"))
			must.ErrorContains(t, err, "changed since the release read it")
			must.NoError(t, <-raced)
			must.Eq(t, "raced", c.kvValues()["race/key"])
		})
	}
}

// A failed atomic upgrade puts the keys back as they were: a changed one
// gets its value again, a new one is deleted, a created-only one too.
func TestRelease_KVEntryAtomicRestore(t *testing.T) {
	ci.Parallel(t)
	for _, backend := range kvBackends {
		t.Run(backend, func(t *testing.T) {
			ci.Parallel(t)
			c, cleanup := newKVReleaseTestClient(t, backend, nil)
			defer cleanup()

			_, err := c.kvApply(c.token, "atomic", false, testKVEntry("app/a", "v1"))
			must.NoError(t, err)

			// A job the job endpoint refuses, applied after the keys.
			bad := testReleaseJob("bad")
			bad.TaskGroups = nil
			created := testKVEntry("app/new", "n")
			created.KVEntry.CreateOnly = true
			isAtomic := true
			_, err = c.applyAs(c.token, "default", "atomic", &structs.ReleaseApplyRequest{
				Pack:   &structs.ReleasePack{Name: "atomic"},
				Atomic: &isAtomic,
				Resources: []*structs.ReleaseResource{
					testKVEntry("app/a", "v2"), testKVEntry("app/b", "b"), created,
					{Type: structs.ReleaseResourceJob, Job: bad},
				},
			})
			must.ErrorContains(t, err, "rolled back")
			must.Eq(t, map[string]string{"app/a": "v1"}, c.kvValues())
		})
	}
}

// testKVEntryPrepared returns a key prepared as the release prepares it.
func testKVEntryPrepared(t *testing.T, c *releaseTestClient, key, value string) *structs.ReleaseResource {
	t.Helper()
	res := testKVEntry(key, value)
	must.NoError(t, c.srv.releases.prepareKVEntry(res.KVEntry, "default"))
	return res
}

// The rights of a key are the Variables rules of its path: write and read
// to apply it, read to plan it, destroy to delete it; a revision shows its
// value only to a reader that may read every key of it.
func TestRelease_KVEntryACL(t *testing.T) {
	ci.Parallel(t)
	for _, backend := range kvBackends {
		t.Run(backend, func(t *testing.T) {
			ci.Parallel(t)
			c, cleanup := newKVReleaseTestClient(t, backend, nil)
			defer cleanup()
			store := c.srv.State()
			release := `capabilities = ["read-job"]
  object "rigger.norca.io/Release" { capabilities = ["read", "write"] }
  object "rigger.norca.io/ReleaseRevision" { capabilities = ["read"] }`
			writer := mock.CreatePolicyAndToken(t, store, 1000, "kv-writer", `namespace "default" {
  `+release+`
  variables { path "consul/kv/app/*" { capabilities = ["read", "write", "list"] } }
}`)
			reader := mock.CreatePolicyAndToken(t, store, 1010, "kv-reader", `namespace "default" {
  `+release+`
  variables { path "consul/kv/app/*" { capabilities = ["read", "list"] } }
}`)
			none := mock.CreatePolicyAndToken(t, store, 1020, "kv-none", `namespace "default" {
  `+release+`
}`)
			secretWriter := mock.CreatePolicyAndToken(t, store, 1030, "kv-secret-reader", `namespace "default" {
  `+release+`
  variables {
    path "consul/kv/app/*" { capabilities = ["read", "write", "list"] }
    path "consul/kv/secret/*" { capabilities = ["read", "write"] }
  }
}`)

			key := testKVEntry("app/x", "1")
			name := "kv-entry consul/kv/app/x"

			// Read only: the plan says what an apply would do, the apply is
			// refused.
			resp, err := c.kvApply(reader.SecretID, "acl", true, key)
			must.NoError(t, err)
			must.Len(t, 1, resp.Changes)
			must.Eq(t, structs.ReleaseChangeCreate, resp.Changes[0].Action)
			must.Eq(t, "the token may not write kv-entry", resp.Changes[0].NotChecked)
			_, err = c.kvApply(reader.SecretID, "acl", false, key)
			must.ErrorContains(t, err, "Permission denied")

			// No rule: the plan does not read the key.
			resp, err = c.kvApply(none.SecretID, "acl", true, key)
			must.NoError(t, err)
			must.Eq(t, "the token may not read kv-entry", resp.Changes[0].NotChecked)

			// Write and read: applied.
			resp, err = c.kvApply(writer.SecretID, "acl", false, key)
			must.NoError(t, err)
			must.Eq(t, map[string]string{name: structs.ReleaseChangeCreate}, changeActions(resp))

			// A key outside the rules is refused.
			_, err = c.kvApply(writer.SecretID, "acl", false, key, testKVEntry("other/y", "2"))
			must.ErrorContains(t, err, "Permission denied")

			// Deleting needs destroy: the writer may not take the key out.
			_, err = c.kvApply(writer.SecretID, "acl", false)
			must.ErrorContains(t, err, "Permission denied")
			must.Eq(t, "1", c.kvValues()["app/x"])

			// A revision with a key the reader may not read has no content
			// for it.
			_, err = c.kvApply(secretWriter.SecretID, "acl2", false, testKVEntry("app/z", "1"), testKVEntry("secret/pw", "hunter2"))
			must.NoError(t, err)
			revision := func(token string) *structs.ReleaseRevision {
				var out structs.SingleReleaseRevisionResponse
				must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Release.GetRevision", &structs.ReleaseRevisionRequest{
					Name: "acl2", Revision: 1,
					QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: token},
				}, &out))
				return out.Revision
			}
			full := revision(secretWriter.SecretID)
			must.NotEq(t, "", full.Spec.Content)
			must.Len(t, 2, full.Resources)
			part := revision(reader.SecretID)
			must.Eq(t, "", part.Spec.Content)
			must.Len(t, 1, part.Resources)
			must.Eq(t, "app/z", part.Resources[0].KVEntry.Key)
		})
	}
}

// A key in Variables and its Variable are never both resources: not of one
// release, not of two.
func TestRelease_KVEntryAndVariable(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newKVReleaseTestClient(t, structs.ReleaseKVBackendVariables, nil)
	defer cleanup()

	variable := func(path string) *structs.ReleaseResource {
		return &structs.ReleaseResource{Type: structs.ReleaseResourceVariable, Variable: &structs.VariableDecrypted{
			VariableMetadata: structs.VariableMetadata{Path: path}, Items: map[string]string{"value": "v"},
		}}
	}

	_, err := c.kvApply(c.token, "both", true, variable("consul/kv/x"), testKVEntry("x", "v"))
	must.ErrorContains(t, err, "which the release also names as a variable")

	_, err = c.kvApply(c.token, "vars", false, variable("consul/kv/y"))
	must.NoError(t, err)
	_, err = c.kvApply(c.token, "keys", false, testKVEntry("y", "v"))
	must.ErrorContains(t, err, `which release "default/vars" owns as a variable`)

	_, err = c.kvApply(c.token, "keys", false, testKVEntry("z", "v"))
	must.NoError(t, err)
	_, err = c.kvApply(c.token, "vars2", false, variable("consul/kv/z"))
	must.ErrorContains(t, err, `a key of the Consul KV that release "default/keys" owns`)
}

// A key the release owns keeps the backend it was written to.
func TestRelease_KVEntryBackendChange(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newKVReleaseTestClient(t, structs.ReleaseKVBackendBus, nil)
	defer cleanup()

	key := func(backend string) *structs.ReleaseResource {
		res := testKVEntry("moving", "v")
		res.KVEntry.Backend = backend
		return res
	}
	_, err := c.kvApply(c.token, "move", false, key(""))
	must.NoError(t, err)
	// auto is the bus here: the same backend.
	_, err = c.kvApply(c.token, "move", false, key(structs.ReleaseKVBackendBus))
	must.NoError(t, err)
	_, err = c.kvApply(c.token, "move", true, key(structs.ReleaseKVBackendVariables))
	must.ErrorContains(t, err, "is kept by the bus backend, the release now writes it to the variables backend")
}

// ConsulKV.List reads either backend with the Variables rules: list on the
// prefix, the keys the token may not read left out.
func TestConsulKVEndpoint_List(t *testing.T) {
	ci.Parallel(t)
	for _, backend := range kvBackends {
		t.Run(backend, func(t *testing.T) {
			ci.Parallel(t)
			c, cleanup := newKVReleaseTestClient(t, backend, nil)
			defer cleanup()
			for key, value := range map[string]string{"app/a": "1", "app/b": "2", "other/c": "3"} {
				c.kvSet(backend, key, value)
			}
			lister := mock.CreatePolicyAndToken(t, c.srv.State(), 1000, "kv-lister", `namespace "default" { variables {
  path "consul/kv/*" { capabilities = ["list"] }
  path "consul/kv/app/*" { capabilities = ["read"] }
} }`)
			denied := mock.CreatePolicyAndToken(t, c.srv.State(), 1010, "kv-app", `namespace "default" { variables {
  path "consul/kv/app/*" { capabilities = ["read"] }
} }`)

			resp, err := c.kvList(c.token, "", "")
			must.NoError(t, err)
			must.Eq(t, backend, resp.Backend)
			must.Eq(t, "consul/kv", resp.Path)
			keys := func(resp *structs.ConsulKVListResponse) []string {
				out := []string{}
				for _, e := range resp.Entries {
					out = append(out, e.Key)
					must.Positive(t, e.ModifyIndex)
				}
				return out
			}
			must.Eq(t, []string{"app/a", "app/b", "other/c"}, keys(resp))
			must.Eq(t, "2", string(resp.Entries[1].Value))

			resp, err = c.kvList(lister.SecretID, "", "")
			must.NoError(t, err)
			must.Eq(t, []string{"app/a", "app/b"}, keys(resp))
			resp, err = c.kvList(c.token, "app/", "")
			must.NoError(t, err)
			must.Eq(t, []string{"app/a", "app/b"}, keys(resp))
			_, err = c.kvList(denied.SecretID, "", "")
			must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())

			_, err = c.kvList(c.token, "", "nats")
			must.ErrorContains(t, err, "bus, variables or auto")
			other := structs.ReleaseKVBackendVariables
			if backend == other {
				other = structs.ReleaseKVBackendBus
			}
			if other == structs.ReleaseKVBackendVariables {
				resp, err = c.kvList(c.token, "", other)
				must.NoError(t, err)
				must.Eq(t, other, resp.Backend)
				must.SliceEmpty(t, resp.Entries)
			} else {
				// No bus on this server: the bus can't be read.
				_, err = c.kvList(c.token, "", other)
				must.ErrorContains(t, err, "not available")
			}
		})
	}
}

// The restore of the bucket of the bus publishes the events of the keys it
// writes and deletes, and the names of its topic and types are those of the
// notice of the bus.
func TestConsulKV_RestorePublishesEvents(t *testing.T) {
	ci.Parallel(t)
	must.Eq(t, bus.ConsulKVTopic, string(structs.TopicConsulKV))
	must.Eq(t, bus.ConsulKVKeySet, structs.TypeConsulKVKeySet)
	must.Eq(t, bus.ConsulKVKeyDeleted, structs.TypeConsulKVKeyDeleted)

	c, cleanup := newKVReleaseTestClient(t, structs.ReleaseKVBackendBus, nil)
	defer cleanup()
	c.kvSet(structs.ReleaseKVBackendBus, "old", "1")
	sub := kvSubscribe(t, c.srv, structs.ReleaseKVBackendBus)

	var reply structs.ConsulKVRestoreResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Operator.ConsulKVRestore", &structs.ConsulKVRestoreRequest{
		Entries:      []*structs.ConsulKVRestoreEntry{{Namespace: "default", Path: "consul/kv", Key: "new", Value: []byte("2")}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &reply))

	seen := map[string]string{}
	for len(seen) < 2 {
		ev := nextKVEvent(t, sub)
		seen[ev.Key] = ev.Type
	}
	must.Eq(t, map[string]string{"old": structs.TypeConsulKVKeyDeleted, "new": structs.TypeConsulKVKeySet}, seen)
}
