// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/go-hclog"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
)

// The streams of the account FEDERATION of a stopped standalone store are
// carried over into another bus with their sequences: a source stream that
// kept only the last of its messages (one per subject), whose snapshot is
// smaller than one chunk (it ends with an empty message without a header),
// an empty stream, an object store of several
// chunks (it ends with a 204) and a mirror that never reached its source. A
// stream the target already has is replaced when it is behind the store and
// kept when it is not.
func TestCarryOverAccount(t *testing.T) {
	ci.Parallel(t)
	srcConfig := federationTestConfig(t, "s1", "us")
	src := startServer(t, srcConfig, newTestAuthz().authorize)
	waitJetStream(t, src)
	_, sjs := federationJetStream(t, src)

	capacity := federationSpec(t, "eu", FederationCapacityStream("us")).SourceConfig(1)
	createStream(t, sjs, capacity)
	for i := range 5 {
		_, err := sjs.Publish(t.Context(), FederationCapacitySubject("us"), []byte(strconv.Itoa(i)))
		must.NoError(t, err)
	}

	createStream(t, sjs, federationSpec(t, "eu", FederationRegistryStream("us")).SourceConfig(1))
	createStream(t, sjs, federationSpec(t, "eu", FederationPackagesStream).SourceConfig(1))
	obs, err := sjs.ObjectStore(t.Context(), FederationPackagesBucket)
	must.NoError(t, err)
	object := make([]byte, 600<<10)
	_, err = rand.Read(object)
	must.NoError(t, err)
	_, err = obs.PutBytes(t.Context(), "1.1-digest", object)
	must.NoError(t, err)
	createStream(t, sjs, federationSpec(t, "eu", FederationConfigStream).MirrorConfig("us", 1))

	names := []string{
		FederationCapacityStream("us"),
		FederationRegistryStream("us"),
		FederationConfigStream,
		FederationPackagesStream,
	}
	want := map[string]jetstream.StreamState{}
	for _, name := range names {
		st, err := sjs.Stream(t.Context(), name)
		must.NoError(t, err)
		want[name] = st.CachedInfo().State
	}
	must.Eq(t, uint64(5), want[capacity.Name].FirstSeq)
	must.Eq(t, uint64(5), want[capacity.Name].LastSeq)
	must.Eq(t, uint64(1), want[capacity.Name].Msgs)
	must.Greater(t, uint64(1), want[FederationPackagesStream].LastSeq)
	src.Shutdown()

	dstConfig := federationTestConfig(t, "s2", "us")
	dst := startServer(t, dstConfig, newTestAuthz().authorize)
	waitJetStream(t, dst)
	dnc, djs := federationJetStream(t, dst)
	// Made meanwhile and behind the store: replaced.
	createStream(t, djs, federationSpec(t, "eu", FederationCapacityStream("us")).SourceConfig(1))

	carried, err := CarryOverAccount(t.Context(), srcConfig.StoreDir, FederationAccountName,
		srcConfig.MaxStorage, dnc, hclog.NewNullLogger())
	must.NoError(t, err)
	must.Eq(t, []CarriedStream{
		{Name: FederationCapacityStream("us"), LastSeq: 5, Replaced: true},
		{Name: FederationRegistryStream("us")},
		{Name: FederationConfigStream},
		{Name: FederationPackagesStream, LastSeq: want[FederationPackagesStream].LastSeq},
	}, carried)

	for _, name := range names {
		st, err := djs.Stream(t.Context(), name)
		must.NoError(t, err, must.Sprintf("stream %s", name))
		got := st.CachedInfo().State
		wantFirst := want[name].FirstSeq
		if want[name].Msgs == 0 {
			// NATS restores an empty stream as one advanced past its
			// last sequence: its first sequence is the next one.
			wantFirst = want[name].LastSeq + 1
		}
		must.Eq(t, wantFirst, got.FirstSeq, must.Sprintf("stream %s", name))
		must.Eq(t, want[name].LastSeq, got.LastSeq, must.Sprintf("stream %s", name))
		must.Eq(t, want[name].Msgs, got.Msgs, must.Sprintf("stream %s", name))
	}
	st, err := djs.Stream(t.Context(), capacity.Name)
	must.NoError(t, err)
	must.Eq(t, uint64(5), st.CachedInfo().State.FirstSeq)
	must.Eq(t, uint64(5), st.CachedInfo().State.LastSeq)
	must.Eq(t, uint64(1), st.CachedInfo().State.Msgs)
	must.Eq(t, []string{FederationCapacitySubject("us")}, st.CachedInfo().Config.Subjects)
	must.Eq(t, int64(1), st.CachedInfo().Config.MaxMsgsPerSubject)
	dobs, err := djs.ObjectStore(t.Context(), FederationPackagesBucket)
	must.NoError(t, err)
	got, err := dobs.GetBytes(t.Context(), "1.1-digest")
	must.NoError(t, err)
	must.Eq(t, object, got)
	mirror, err := djs.Stream(t.Context(), FederationConfigStream)
	must.NoError(t, err)
	mcfg := mirror.CachedInfo().Config
	must.NotNil(t, mcfg.Mirror)
	must.Eq(t, FederationConfigStream, mcfg.Mirror.Name)
	must.NotNil(t, mcfg.Mirror.External)
	must.Eq(t, "$JS.fed-eu.API", mcfg.Mirror.External.APIPrefix)
	must.Len(t, 0, mcfg.Subjects)
	// The restored empty stream goes on at the store's next sequence.
	ack, err := djs.Publish(t.Context(), FederationRegistrySubject("us"), []byte("first"))
	must.NoError(t, err)
	must.Eq(t, uint64(1), ack.Sequence)

	// Ahead of the store: kept, like every stream at the store's sequence.
	_, err = djs.Publish(t.Context(), FederationCapacitySubject("us"), []byte("newer"))
	must.NoError(t, err)
	carried, err = CarryOverAccount(t.Context(), srcConfig.StoreDir, FederationAccountName,
		srcConfig.MaxStorage, dnc, hclog.NewNullLogger())
	must.NoError(t, err)
	must.Eq(t, []CarriedStream{
		{Name: FederationCapacityStream("us"), LastSeq: 6, Kept: true},
		{Name: FederationRegistryStream("us"), LastSeq: 1, Kept: true},
		{Name: FederationConfigStream, Kept: true},
		{Name: FederationPackagesStream, LastSeq: want[FederationPackagesStream].LastSeq, Kept: true},
	}, carried)
	st, err = djs.Stream(t.Context(), capacity.Name)
	must.NoError(t, err)
	must.Eq(t, uint64(6), st.CachedInfo().State.LastSeq)
	must.Eq(t, uint64(1), st.CachedInfo().State.Msgs)

	// A missing store has no streams; another account than FEDERATION is
	// refused.
	missing := dstConfig.StoreDir + ".missing"
	t.Cleanup(func() { _ = os.RemoveAll(missing) })
	carried, err = CarryOverAccount(t.Context(), missing, FederationAccountName,
		srcConfig.MaxStorage, dnc, hclog.NewNullLogger())
	must.NoError(t, err)
	must.SliceEmpty(t, carried)
	for _, account := range []string{AccountName, "OTHER"} {
		_, err = CarryOverAccount(t.Context(), srcConfig.StoreDir, account,
			srcConfig.MaxStorage, dnc, hclog.NewNullLogger())
		must.ErrorContains(t, err, "only the account FEDERATION can be carried over, not "+account)
	}
}

// A stream that can't be carried over fails the call with a StreamCarryError
// naming it, after the streams before it: the object store of 600 KiB does
// not fit in a FEDERATION account of 64 KiB.
func TestCarryOverAccount_ErrorNamesStream(t *testing.T) {
	ci.Parallel(t)
	srcConfig := federationTestConfig(t, "s1", "us")
	src := startServer(t, srcConfig, newTestAuthz().authorize)
	waitJetStream(t, src)
	_, sjs := federationJetStream(t, src)
	createStream(t, sjs, federationSpec(t, "eu", FederationCapacityStream("us")).SourceConfig(1))
	_, err := sjs.Publish(t.Context(), FederationCapacitySubject("us"), []byte("capacity"))
	must.NoError(t, err)
	createStream(t, sjs, federationSpec(t, "eu", FederationPackagesStream).SourceConfig(1))
	obs, err := sjs.ObjectStore(t.Context(), FederationPackagesBucket)
	must.NoError(t, err)
	object := make([]byte, 600<<10)
	_, err = rand.Read(object)
	must.NoError(t, err)
	_, err = obs.PutBytes(t.Context(), "1.1-digest", object)
	must.NoError(t, err)
	src.Shutdown()

	dstConfig := federationTestConfig(t, "s2", "us")
	dstConfig.FederationMaxBytes = 64 << 10
	dst := startServer(t, dstConfig, newTestAuthz().authorize)
	waitJetStream(t, dst)
	dnc, djs := federationJetStream(t, dst)

	carried, err := CarryOverAccount(t.Context(), srcConfig.StoreDir, FederationAccountName,
		srcConfig.MaxStorage, dnc, hclog.NewNullLogger())
	var failed *StreamCarryError
	must.True(t, errors.As(err, &failed), must.Sprintf("error %v", err))
	must.Eq(t, FederationPackagesStream, failed.Stream)
	must.Eq(t, FederationAccountName, failed.Account)
	must.Eq(t, []CarriedStream{{Name: FederationCapacityStream("us"), LastSeq: 1}}, carried)
	_, err = djs.Stream(t.Context(), FederationPackagesStream)
	must.ErrorIs(t, err, jetstream.ErrStreamNotFound)
}

// startFederationCluster starts two clustered servers of the region us with
// the federation on, routed to each other, and waits until a stream of two
// replicas can be placed: JetStream reports ready before the meta leader
// knows both servers as peers.
func startFederationCluster(t *testing.T) (*Server, *Server) {
	t.Helper()
	authz := newTestAuthz()
	c1 := federationTestConfig(t, "s1", "us")
	c1.Clustered = true
	c2 := federationTestConfig(t, "s2", "us")
	c2.Clustered = true
	s1 := startServer(t, c1, authz.authorize)
	s2 := startServer(t, c2, authz.authorize)
	must.NoError(t, s1.SetRoutes([]string{net.JoinHostPort(c2.BindAddr, strconv.Itoa(c2.ClusterPort))}))
	must.NoError(t, s2.SetRoutes([]string{net.JoinHostPort(c1.BindAddr, strconv.Itoa(c1.ClusterPort))}))
	waitJetStream(t, s1)
	waitJetStream(t, s2)
	_, js := federationJetStream(t, s1)
	testutil.WaitForResult(func() (bool, error) {
		_, err := js.CreateStream(t.Context(), jetstream.StreamConfig{Name: "PROBE", Subjects: []string{"probe"}, Replicas: 2})
		return err == nil, err
	}, func(err error) { t.Fatal(err) })
	return s1, s2
}

// A restore whose request went unanswered may still run on a clustered
// target; without chunks it stalls and stays under its name: the stream is
// not found, the list names it, and another restore of it is refused.
// DeleteFailedRestore deletes it, after which the name can be restored again.
// It keeps a live stream of the name, and finds nothing to delete for a name
// that is not there.
func TestDeleteFailedRestore(t *testing.T) {
	ci.Parallel(t)
	s1, _ := startFederationCluster(t)
	nc, js := federationJetStream(t, s1)

	raw, err := json.Marshal(jetstream.StreamConfig{Name: "GHOST", Subjects: []string{"ghost.>"}, Storage: jetstream.FileStorage})
	must.NoError(t, err)
	restore := func() natsserver.JSApiStreamRestoreResponse {
		t.Helper()
		answer, err := apiRequest(t.Context(), nc, "$JS.API.STREAM.RESTORE.GHOST", restoreRequest{
			Config: raw,
			State:  json.RawMessage(`{"messages":1,"bytes":1,"first_seq":1,"last_seq":1}`),
		})
		must.NoError(t, err)
		var r natsserver.JSApiStreamRestoreResponse
		must.NoError(t, json.Unmarshal(answer.Data, &r))
		return r
	}
	done, err := nc.SubscribeSync("$JS.EVENT.ADVISORY.STREAM.RESTORE_COMPLETE.GHOST")
	must.NoError(t, err)
	must.NoError(t, nc.Flush())
	// The answer is dropped, as if it never came, and no chunk is sent: the
	// restore stalls after 5 seconds.
	must.Nil(t, restore().Error)
	_, err = done.NextMsg(20 * time.Second)
	must.NoError(t, err, must.Sprint("the restore did not end"))

	_, err = js.Stream(t.Context(), "GHOST")
	must.ErrorIs(t, err, jetstream.ErrStreamNotFound)
	listed, err := streamListed(t.Context(), js, "GHOST")
	must.NoError(t, err)
	must.True(t, listed)
	refused := restore().Error
	must.NotNil(t, refused)
	must.Eq(t, uint16(natsserver.JSStreamNameExistRestoreFailedErr), refused.ErrCode)

	deleted, err := DeleteFailedRestore(t.Context(), js, "GHOST")
	must.NoError(t, err)
	must.True(t, deleted)
	listed, err = streamListed(t.Context(), js, "GHOST")
	must.NoError(t, err)
	must.False(t, listed)
	again := restore()
	must.Nil(t, again.Error)
	must.NoError(t, cleanupRestore(t.Context(), nc, again.DeliverSubject, "GHOST"))

	// A live stream of the name is kept, with its messages.
	createStream(t, js, jetstream.StreamConfig{Name: "LIVE", Subjects: []string{"live.>"}, Replicas: 2})
	_, err = js.Publish(t.Context(), "live.a", []byte("x"))
	must.NoError(t, err)
	deleted, err = DeleteFailedRestore(t.Context(), js, "LIVE")
	must.NoError(t, err)
	must.False(t, deleted)
	live, err := js.Stream(t.Context(), "LIVE")
	must.NoError(t, err)
	must.Eq(t, uint64(1), live.CachedInfo().State.LastSeq)

	deleted, err = DeleteFailedRestore(t.Context(), js, "NONE")
	must.NoError(t, err)
	must.False(t, deleted)
}

// A carry-over into a server of a cluster that does not lead the restore
// succeeds every time: the restore subscribes to its chunks on the server
// that leads its stream (the meta leader's pick), and the first chunk may be
// sent before this server learned of the subscription over its route. Without
// the wait for the restore's interest, about one in ten failed with no
// responders.
func TestCarryOverAccount_IntoClusterFollower(t *testing.T) {
	ci.Parallel(t)
	srcConfig := federationTestConfig(t, "src", "us")
	src := startServer(t, srcConfig, newTestAuthz().authorize)
	waitJetStream(t, src)
	_, sjs := federationJetStream(t, src)
	capacity := federationSpec(t, "eu", FederationCapacityStream("us")).SourceConfig(1)
	createStream(t, sjs, capacity)
	_, err := sjs.Publish(t.Context(), FederationCapacitySubject("us"), []byte("capacity"))
	must.NoError(t, err)
	src.Shutdown()

	s1, s2 := startFederationCluster(t)
	jsz, err := s1.server().Jsz(&natsserver.JSzOptions{})
	must.NoError(t, err)
	follower := s1
	if jsz.Meta.Leader == s1.config.ServerName {
		follower = s2
	}
	dnc, djs := federationJetStream(t, follower)

	for i := range 30 {
		carried, err := CarryOverAccount(t.Context(), srcConfig.StoreDir, FederationAccountName,
			srcConfig.MaxStorage, dnc, hclog.NewNullLogger())
		must.NoError(t, err, must.Sprintf("carry-over %d", i))
		must.Eq(t, []CarriedStream{{Name: capacity.Name, LastSeq: 1}}, carried)
		must.NoError(t, djs.DeleteStream(t.Context(), capacity.Name))
	}
}

// A restore whose source fails or stops sending leaves no stream behind in
// the target, although the restore makes the stream with its first chunk,
// and a stalled source ends the restore within the deadline of the caller.
func TestCarryOverAccount_SourceFails(t *testing.T) {
	ci.Parallel(t)
	s := startServer(t, federationTestConfig(t, "s1", "us"), newTestAuthz().authorize)
	waitJetStream(t, s)

	// The real source: a stream of the account NORCA whose snapshot has
	// more than one s2 block (1 MiB) of incompressible data, so a restore
	// that got only part of the chunks has made the stream with some of the
	// messages; the restore goes into the account FEDERATION.
	nc, err := s.Connect()
	must.NoError(t, err)
	defer nc.Close()
	njs, err := jetstream.New(nc)
	must.NoError(t, err)
	createStream(t, njs, jetstream.StreamConfig{Name: "SNAP", Subjects: []string{"snap.>"}})
	for i := range 12 {
		payload := make([]byte, 160<<10)
		_, err := rand.Read(payload)
		must.NoError(t, err)
		_, err = njs.Publish(t.Context(), "snap."+strconv.Itoa(i), payload)
		must.NoError(t, err)
	}
	dnc, djs := federationJetStream(t, s)

	tests := []struct {
		name string
		// relay is how many chunks reach the restore, all when negative.
		relay int
		// end is the status of the end of the snapshot, none when empty.
		end      string
		deadline time.Duration
		// made is how many messages the restored stream holds before the
		// end of the snapshot.
		made uint64
	}{
		{name: "source fails after the last chunk", relay: -1, end: "500", deadline: time.Minute, made: 12},
		// 9 chunks of 128 KiB hold the first s2 block.
		{name: "source stops sending", relay: 9, deadline: 3 * time.Second, made: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var made atomic.Bool
			fake := fakeSnapshotSource(t, nc, tt.relay, tt.end, func() {
				for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
					st, err := djs.Stream(t.Context(), "SNAP")
					if err == nil && st.CachedInfo().State.Msgs >= tt.made {
						made.Store(true)
						return
					}
				}
			})

			ctx, cancel := context.WithTimeout(t.Context(), tt.deadline)
			defer cancel()
			start := time.Now()
			_, err := streamSnapshotRestore(ctx, fake, dnc, "SNAP")
			must.Error(t, err)
			must.Less(t, tt.deadline+restoreCleanupWait, time.Since(start))
			must.True(t, made.Load(), must.Sprint("the restore never made the stream"))
			_, err = djs.Stream(t.Context(), "SNAP")
			must.ErrorIs(t, err, jetstream.ErrStreamNotFound)
		})
	}
}

// fakeSnapshotSource is a connection to a server without JetStream whose
// snapshot requests are answered with the snapshots of real: it relays the
// first relay chunks (all when negative), acknowledging them to real itself,
// and swallows the rest. Once the real snapshot ends it calls beforeEnd and
// ends the relayed snapshot with the status end, or not at all when end is
// empty.
func fakeSnapshotSource(t *testing.T, real *nats.Conn, relay int, end string, beforeEnd func()) *nats.Conn {
	t.Helper()
	ns, err := natsserver.NewServer(&natsserver.Options{DontListen: true, NoSigs: true})
	must.NoError(t, err)
	go ns.Start()
	t.Cleanup(func() {
		ns.Shutdown()
		ns.WaitForShutdown()
	})
	must.True(t, ns.ReadyForConnections(startTimeout))
	fake, err := nats.Connect("", nats.InProcessServer(ns))
	must.NoError(t, err)
	t.Cleanup(fake.Close)
	responder, err := nats.Connect("", nats.InProcessServer(ns))
	must.NoError(t, err)
	t.Cleanup(responder.Close)

	_, err = responder.Subscribe("$JS.API.STREAM.SNAPSHOT.*", func(m *nats.Msg) {
		var req natsserver.JSApiStreamSnapshotRequest
		if err := json.Unmarshal(m.Data, &req); err != nil {
			t.Errorf("snapshot request: %v", err)
			return
		}
		inbox := real.NewInbox()
		sub, err := real.SubscribeSync(inbox)
		if err != nil {
			t.Errorf("subscribing to the real snapshot: %v", err)
			return
		}
		defer func() { _ = sub.Unsubscribe() }()
		body, err := json.Marshal(natsserver.JSApiStreamSnapshotRequest{DeliverSubject: inbox, NoConsumers: true})
		if err != nil {
			t.Errorf("real snapshot request: %v", err)
			return
		}
		answer, err := real.Request(m.Subject, body, 5*time.Second)
		if err != nil {
			t.Errorf("real snapshot request: %v", err)
			return
		}
		if err := m.Respond(answer.Data); err != nil {
			t.Errorf("answering the snapshot request: %v", err)
			return
		}
		for sent := 0; ; {
			chunk, err := sub.NextMsg(10 * time.Second)
			if errors.Is(err, nats.ErrConnectionClosed) || errors.Is(err, nats.ErrBadSubscription) {
				return
			}
			if err != nil {
				t.Errorf("real snapshot: %v", err)
				return
			}
			if len(chunk.Data) == 0 {
				beforeEnd()
				if end != "" {
					_ = responder.PublishMsg(&nats.Msg{
						Subject: req.DeliverSubject,
						Header:  nats.Header{"Status": []string{end}, "Description": []string{"test failure"}},
					})
				}
				return
			}
			if chunk.Reply != "" {
				_ = real.Publish(chunk.Reply, nil)
			}
			if relay >= 0 && sent >= relay {
				continue
			}
			sent++
			out := &nats.Msg{Subject: req.DeliverSubject, Data: chunk.Data}
			if chunk.Reply != "" {
				out.Reply = "fake.ack." + strconv.Itoa(sent)
			}
			if err := responder.PublishMsg(out); err != nil {
				t.Errorf("relaying a chunk: %v", err)
				return
			}
		}
	})
	must.NoError(t, err)
	must.NoError(t, responder.Flush())
	return fake
}
