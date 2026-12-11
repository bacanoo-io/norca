// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
)

// TestBusServer_BusRuleInternalSubjects checks that a bus rule stays outside
// JetStream and the subjects of the servers and nodes: the bucket of the
// Consul KV ($KV), the JetStream API and its internals ($JS, $JSC, $NRG),
// the deliveries to the leaf readers (_R_) and the telemetry of the nodes.
// A management token still reaches them.
func TestBusServer_BusRuleInternalSubjects(t *testing.T) {
	ci.Parallel(t)

	s1, root, cleanup := TestACLServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)
	st := s1.fsm.State()

	internal := []string{
		"$KV.consul-kv.>", "$KV.>", "$JS.API.>", "$JS.ACK.>", "$JSC.>", "$NRG.>", "_R_.>",
		"norca.telemetry.>", "norca.telemetry.global.*",
		// The services every account imports from the NATS system account
		// and the inboxes of the servers' own connections.
		"$SYS.REQ.USER.INFO", "$SYS.>", bus.InternalInboxPrefix + ".>",
		// The subjects the servers answer the reader accounts on.
		bus.ReaderStreamInfoSubject + ".>", "$NORCA.>",
	}

	// The subjects a connection gets from the rule.
	grant := &acl.BusGrant{
		Subscribe: append([]string{"app.>"}, internal...),
		Publish:   append([]string{"app.>", "norca.custom.notice"}, internal...),
	}
	publish, subscribe, dropped := s1.busGrantSubjects(grant, &acl.CDCGrant{})
	must.Eq(t, []string{"app.>"}, subscribe, must.Sprint("subscribe subjects of the bus rule"))
	must.Eq(t, []string{"app.>", "norca.custom.notice"}, publish, must.Sprint("publish subjects of the bus rule"))
	must.Eq(t, 2*len(internal), dropped)

	// The same on a connection.
	policy := mock.ACLPolicy()
	policy.Name = "bus-internal"
	policy.Rules = `bus {
  subscribe = ["app.>", "$KV.consul-kv.>", "_R_.>", "$JS.API.>"]
  publish   = ["app.>", "$KV.consul-kv.>", "norca.telemetry.>"]
}`
	policy.SetHash()
	must.NoError(t, st.UpsertACLPolicies(structs.MsgTypeTestSetup, 100, []*structs.ACLPolicy{policy}))
	token := mock.ACLToken()
	token.Policies = []string{policy.Name}
	token.SetHash()
	must.NoError(t, st.UpsertACLTokens(structs.MsgTypeTestSetup, 101, []*structs.ACLToken{token}))

	connect := func(secret, accessor string) (*spy, *nats.Conn) {
		s := &spy{}
		nc, err := nats.Connect(busURL(s1), nats.Token(secret), nats.ErrorHandler(s.failure),
			nats.CustomInboxPrefix(bus.InboxPrefix+"."+accessor))
		must.NoError(t, err)
		t.Cleanup(nc.Close)
		for _, subject := range []string{"app.>", "$KV.consul-kv.>", "_R_.>", "$JS.API.>"} {
			_, err := nc.Subscribe(subject, s.message)
			must.NoError(t, err) // the refusal comes from the server, later
		}
		must.NoError(t, nc.Flush())
		return s, nc
	}
	userSpy, userConn := connect(token.SecretID, token.AccessorID)
	rootSpy, _ := connect(root.SecretID, root.AccessorID)

	// The servers write a key of the Consul KV.
	srv, err := s1.bus.Connect()
	must.NoError(t, err)
	defer srv.Close()
	js, err := jetstream.New(srv)
	must.NoError(t, err)
	var kv jetstream.KeyValue
	waitBus(t, func() (bool, error) {
		kv, err = js.KeyValue(t.Context(), bus.ConsulKVBucket)
		return err == nil, err
	})
	_, err = kv.Put(t.Context(), "probe.key", []byte("SEALED-VALUE"))
	must.NoError(t, err)

	// The connection writes the bucket and reports a usage in the name of a
	// node; its own subject works.
	must.NoError(t, userConn.Publish("$KV.consul-kv.forged.key", []byte("FORGED-VALUE")))
	must.NoError(t, userConn.Publish(structs.BusTelemetrySubject("global", "some-node"), []byte("{}")))
	must.NoError(t, userConn.Publish("app.hello", []byte("APP-MESSAGE")))
	must.NoError(t, userConn.Flush())

	contains := func(list []string, part string) bool {
		for _, m := range list {
			if strings.Contains(m, part) {
				return true
			}
		}
		return false
	}
	waitBus(t, func() (bool, error) {
		seen, _ := rootSpy.result()
		return contains(seen, "SEALED-VALUE") && contains(seen, "APP-MESSAGE"), nil
	})
	waitBus(t, func() (bool, error) {
		seen, _ := userSpy.result()
		return contains(seen, "APP-MESSAGE"), nil
	})
	time.Sleep(500 * time.Millisecond)

	seen, errs := userSpy.result()
	for _, m := range seen {
		if !strings.HasPrefix(m, "app.") {
			t.Errorf("the bus rule received %.120s", m)
		}
	}
	for _, subject := range []string{`"$KV.consul-kv.>"`, `"_R_.>"`, `"$JS.API.>"`} {
		must.True(t, contains(errs, "Subscription to "+subject), must.Sprintf("%s not refused: %v", subject, errs))
	}
	must.True(t, contains(errs, `Publish to "$KV.consul-kv.forged.key"`), must.Sprintf("errors: %v", errs))
	must.True(t, contains(errs, `Publish to "norca.telemetry.global.some-node"`), must.Sprintf("errors: %v", errs))

	// The forged key is not in the bucket.
	_, err = kv.Get(t.Context(), "forged.key")
	must.ErrorIs(t, err, jetstream.ErrKeyNotFound)

	// The management token is not restricted.
	_, rootErrs := rootSpy.result()
	must.SliceEmpty(t, rootErrs)
}

// TestTelemetryStream_ReportedSubject checks that the telemetry stream takes
// the usage reports of the nodes and the values the servers publish for
// reported metrics.
func TestTelemetryStream_ReportedSubject(t *testing.T) {
	ci.Parallel(t)

	s1, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)
	js := busJS(t, s1)

	var info *jetstream.StreamInfo
	waitBus(t, func() (bool, error) {
		stream, err := js.Stream(t.Context(), bus.TelemetryStreamName("global"))
		if err != nil {
			return false, err
		}
		info, err = stream.Info(t.Context())
		return err == nil, err
	})
	must.Eq(t, []string{"norca.telemetry.global.*", "norca.telemetry.global.reported.*"}, info.Config.Subjects)
}

// TestBusGrant_NodeCannotPublishReported checks that a node, whatever its ID,
// can publish its own usage subject only: not the subject of the reported
// values, which only the servers publish on. The subject of a node ID with the
// token "reported" is norca.telemetry.<region>.reported, one token short of
// the subjects of the servers.
func TestBusGrant_NodeCannotPublishReported(t *testing.T) {
	ci.Parallel(t)

	s1, _, cleanup := TestACLServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)

	reported := structs.BusReportedSubject("global", "srv-1")

	// The state keeps UUIDs as node IDs, but the subject of an ID with the
	// token "reported" must still be apart from the subjects of the servers.
	must.False(t, bus.SubjectsCollide(structs.BusTelemetrySubject("global", "reported"), reported))
	for _, pattern := range bus.TelemetrySubjects("global") {
		must.True(t, bus.SubjectsCollide(pattern, reported) == (pattern == "norca.telemetry.global.reported.*"),
			must.Sprintf("%q and the reported subject", pattern))
	}

	node := mock.Node()
	must.NoError(t, s1.fsm.State().UpsertNode(structs.MsgTypeTestSetup, 100, node))

	grant, err := s1.busAuthorize(bus.Credentials{Username: node.ID, Password: node.SecretID})
	must.NoError(t, err)
	must.Eq(t, bus.KindNode, grant.Kind)
	must.False(t, grant.All)
	must.Eq(t, []string{structs.BusTelemetrySubject("global", node.ID)}, grant.Publish)

	for _, allowed := range grant.Publish {
		must.False(t, bus.SubjectsCollide(allowed, reported),
			must.Sprintf("the node may publish on %q, which reaches %q", allowed, reported))
	}

	// The connection of the node is refused the subject too.
	nc, err := nats.Connect(busURL(s1), nats.UserInfo(node.ID, node.SecretID))
	must.NoError(t, err)
	defer nc.Close()
	must.NoError(t, nc.Publish(reported, []byte("{}")))
	must.NoError(t, nc.Flush())
	waitBus(t, func() (bool, error) {
		err := nc.LastError()
		return err != nil && strings.Contains(err.Error(), "Permissions Violation"), err
	})
}
