// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
)

func TestFederationNames(t *testing.T) {
	t.Parallel()

	must.Eq(t, "fed-eu", FederationDomain("eu"))
	must.Eq(t, "fed-eu_west", FederationDomain("eu.west"))
	must.Eq(t, "FED_CAPACITY_us-east", FederationCapacityStream("us-east"))
	must.Eq(t, "FED_REGISTRY_us-east", FederationRegistryStream("us-east"))
	must.Eq(t, "norca.federation.capacity.ap", FederationCapacitySubject("ap"))
	must.Eq(t, "norca.federation.registry.ap", FederationRegistrySubject("ap"))
	must.Eq(t, "OBJ_fed-packages", FederationPackagesStream)
	must.Eq(t, "KV_fed-config", FederationConfigStream)
	must.Eq(t, "FEDM_eu_us", FederationMirrorConsumer("eu", "us"))
	must.Eq(t, "_NORCA_FEDD.eu.us.KV_fed-config", FederationDeliverSubject("eu", "us", "KV_fed-config"))

	// The mapping moved to structs; the bucket of Rigger is unchanged.
	must.Eq(t, "NORCA_RIGGER_BUNDLES_a_b", RiggerBundleBucket("a.b"))
}

func TestFederationStreamSpecs(t *testing.T) {
	t.Parallel()

	specs := FederationStreamSpecs("eu", []string{"us", "eu", "ap"})
	names := make([]string, 0, len(specs))
	for _, s := range specs {
		names = append(names, s.Name)
	}
	must.Eq(t, []string{
		"OBJ_fed-packages",
		"KV_fed-config",
		"FED_CAPACITY_ap",
		"FED_REGISTRY_ap",
		"FED_CAPACITY_eu",
		"FED_REGISTRY_eu",
		"FED_CAPACITY_us",
		"FED_REGISTRY_us",
	}, names)

	for _, s := range specs[:2] {
		must.Eq(t, "eu", s.SourceRegion, must.Sprintf("stream %s", s.Name))
	}
	wantSubjects := []string{
		"norca.federation.capacity.ap",
		"norca.federation.registry.ap",
		"norca.federation.capacity.eu",
		"norca.federation.registry.eu",
		"norca.federation.capacity.us",
		"norca.federation.registry.us",
	}
	regions := []string{"ap", "ap", "eu", "eu", "us", "us"}
	for i, s := range specs[2:] {
		must.Eq(t, []string{wantSubjects[i]}, s.Subjects, must.Sprintf("stream %s", s.Name))
		must.Eq(t, regions[i], s.SourceRegion, must.Sprintf("stream %s", s.Name))
	}
}

func TestFederationStreamSpec_Configs(t *testing.T) {
	t.Parallel()

	specs := map[string]FederationStreamSpec{}
	for _, s := range FederationStreamSpecs("eu", []string{"eu", "us"}) {
		specs[s.Name] = s
	}

	t.Run("object store source", func(t *testing.T) {
		cfg := specs[FederationPackagesStream].SourceConfig(3)
		must.Eq(t, FederationPackagesStream, cfg.Name)
		must.Eq(t, []string{"$O.fed-packages.C.>", "$O.fed-packages.M.>"}, cfg.Subjects)
		must.Eq(t, jetstream.DiscardNew, cfg.Discard)
		must.True(t, cfg.AllowRollup)
		must.True(t, cfg.AllowDirect)
		must.Eq(t, jetstream.FileStorage, cfg.Storage)
		must.Eq(t, 3, cfg.Replicas)
		must.Eq(t, int64(-1), cfg.MaxBytes)
		must.Nil(t, cfg.Mirror)
	})

	t.Run("key value source", func(t *testing.T) {
		cfg := specs[FederationConfigStream].SourceConfig(1)
		must.Eq(t, FederationConfigStream, cfg.Name)
		must.Eq(t, []string{"$KV.fed-config.>"}, cfg.Subjects)
		must.Eq(t, int64(1), cfg.MaxMsgsPerSubject)
		must.True(t, cfg.AllowRollup)
		must.True(t, cfg.DenyDelete)
		must.True(t, cfg.AllowDirect)
		must.Eq(t, jetstream.DiscardNew, cfg.Discard)
		must.Eq(t, 2*time.Minute, cfg.Duplicates)
		must.Eq(t, jetstream.FileStorage, cfg.Storage)
		must.Eq(t, int64(-1), cfg.MaxBytes)
	})

	t.Run("capacity and registry sources", func(t *testing.T) {
		for _, tt := range []struct{ name, subject string }{
			{"FED_CAPACITY_us", "norca.federation.capacity.us"},
			{"FED_REGISTRY_us", "norca.federation.registry.us"},
			{"FED_CAPACITY_eu", "norca.federation.capacity.eu"},
		} {
			cfg := specs[tt.name].SourceConfig(1)
			must.Eq(t, tt.name, cfg.Name)
			must.Eq(t, []string{tt.subject}, cfg.Subjects, must.Sprintf("stream %s", tt.name))
			must.Eq(t, int64(1), cfg.MaxMsgsPerSubject)
			must.Eq(t, jetstream.FileStorage, cfg.Storage)
			must.Eq(t, int64(-1), cfg.MaxBytes)
		}
	})

	t.Run("mirrors differ from the sources by the mirror only", func(t *testing.T) {
		for name, spec := range specs {
			src := spec.SourceConfig(3)
			mir := spec.MirrorConfig("ap", 3)
			must.Eq(t, name, mir.Name)
			must.Len(t, 0, mir.Subjects, must.Sprintf("stream %s", name))
			must.NotNil(t, mir.Mirror, must.Sprintf("stream %s", name))
			must.Eq(t, name, mir.Mirror.Name)
			must.Eq(t, FederationDomain(spec.SourceRegion), mir.Mirror.Domain)
			// The mirror in ap follows the durable of its pair, on the
			// delivery subject of the pair; the durable sets the position.
			must.Eq(t, &jetstream.StreamConsumerSource{
				Name:           FederationMirrorConsumer(spec.SourceRegion, "ap"),
				DeliverSubject: FederationDeliverSubject(spec.SourceRegion, "ap", name),
			}, mir.Mirror.Consumer, must.Sprintf("stream %s", name))
			must.Eq(t, uint64(0), mir.Mirror.OptStartSeq)
			must.Eq(t, "", mir.Mirror.FilterSubject)
			must.Nil(t, mir.Mirror.External)
			must.False(t, mir.MirrorDirect)
			must.Eq(t, src.Storage, mir.Storage)
			must.Eq(t, src.Replicas, mir.Replicas)
			must.Eq(t, src.MaxBytes, mir.MaxBytes)
			must.Eq(t, src.MaxMsgsPerSubject, mir.MaxMsgsPerSubject)
			must.Eq(t, src.Discard, mir.Discard)
			must.Eq(t, src.AllowRollup, mir.AllowRollup)
			must.Eq(t, src.DenyDelete, mir.DenyDelete)
			must.Eq(t, src.AllowDirect, mir.AllowDirect)
			must.Eq(t, src.Duplicates, mir.Duplicates)
		}
	})

	t.Run("mirror of a region stream points to its own region", func(t *testing.T) {
		mir := specs["FED_CAPACITY_us"].MirrorConfig("eu", 1)
		must.Eq(t, "fed-us", mir.Mirror.Domain)
		must.Eq(t, "FEDM_us_eu", mir.Mirror.Consumer.Name)
		must.Eq(t, "_NORCA_FEDD.us.eu.FED_CAPACITY_us", mir.Mirror.Consumer.DeliverSubject)
		mir = specs[FederationConfigStream].MirrorConfig("us", 1)
		must.Eq(t, "fed-eu", mir.Mirror.Domain)
		must.Eq(t, "FEDM_eu_us", mir.Mirror.Consumer.Name)
		must.Eq(t, "_NORCA_FEDD.eu.us.KV_fed-config", mir.Mirror.Consumer.DeliverSubject)
	})

	// Every source and mirror keeps its messages by its limits only: with
	// WorkQueue or Interest retention an ack of one durable would remove a
	// message the durables of the other regions still have to deliver, and
	// WorkQueue allows one consumer only.
	t.Run("retention is limits", func(t *testing.T) {
		for name, spec := range specs {
			must.Eq(t, jetstream.LimitsPolicy, spec.SourceConfig(3).Retention, must.Sprintf("source %s", name))
			must.Eq(t, jetstream.LimitsPolicy, spec.MirrorConfig("ap", 3).Retention, must.Sprintf("mirror %s", name))
		}
	})
}

// waitJetStream waits until the bus can be used for JetStream.
func waitJetStream(t *testing.T, s *Server) {
	t.Helper()
	testutil.WaitForResult(func() (bool, error) {
		return s.JetStreamReady(), errors.New("no JetStream meta leader")
	}, func(err error) { t.Fatal(err) })
}

func mustStatus(t *testing.T, s *Server) *structs.BusStatus {
	t.Helper()
	st, err := s.Status()
	must.NoError(t, err)
	return st
}

// The account FEDERATION has the storage limit of the federation, file
// storage only, and streams of its own beside those of NORCA. The account
// FEDLINK of the links has no JetStream.
func TestFederation_Account(t *testing.T) {
	ci.Parallel(t)
	c := federationTestConfig(t, "s1", "eu")
	c.FederationMaxBytes = 8 << 20
	s := startServer(t, c, newTestAuthz().authorize)
	waitJetStream(t, s)

	fed, err := s.ConnectFederation()
	must.NoError(t, err)
	defer fed.Close()
	fjs, err := jetstream.New(fed)
	must.NoError(t, err)

	info, err := fjs.AccountInfo(t.Context())
	must.NoError(t, err)
	must.Eq(t, int64(8<<20), info.Limits.MaxStore)
	must.Eq(t, int64(0), info.Limits.MaxMemory)

	cfg := jetstream.StreamConfig{Name: "SAME", Subjects: []string{"same.>"}, Storage: jetstream.FileStorage}
	createStream(t, fjs, cfg)
	cfg.Storage = jetstream.MemoryStorage
	cfg.Name, cfg.Subjects = "MEM", []string{"mem.>"}
	_, err = fjs.CreateStream(t.Context(), cfg)
	must.Error(t, err, must.Sprint("a memory stream in the account FEDERATION"))

	// The same name in NORCA is another stream.
	nc, err := s.Connect()
	must.NoError(t, err)
	defer nc.Close()
	njs, err := jetstream.New(nc)
	must.NoError(t, err)
	createStream(t, njs, jetstream.StreamConfig{Name: "SAME", Subjects: []string{"other.>"}})
	_, err = njs.Stream(t.Context(), "MEM")
	must.ErrorIs(t, err, jetstream.ErrStreamNotFound)
	fs, err := fjs.Stream(t.Context(), "SAME")
	must.NoError(t, err)
	must.Eq(t, []string{"same.>"}, fs.CachedInfo().Config.Subjects)

	// The link account FEDLINK is declared beside them, without JetStream.
	link, err := s.server().LookupAccount(FederationLinkAccountName)
	must.NoError(t, err)
	must.False(t, link.JetStreamEnabled())
	fedAcc, err := s.server().LookupAccount(FederationAccountName)
	must.NoError(t, err)
	must.True(t, fedAcc.JetStreamEnabled())

	// The federation connection keeps the inbox of NATS, or the one of its
	// options: the answers from other regions come back on _R_ subjects of
	// the service imports, never on a reply subject the caller chose.
	must.StrHasPrefix(t, nats.InboxPrefix, fed.NewRespInbox())
	own, err := s.ConnectFederation(nats.CustomInboxPrefix("_OWN"))
	must.NoError(t, err)
	defer own.Close()
	must.StrHasPrefix(t, "_OWN.", own.NewRespInbox())
}

// Without the federation the account is declared but holds no stream: it
// books none of the storage of the server.
func TestFederation_AccountWithoutFederation(t *testing.T) {
	ci.Parallel(t)
	s := startServer(t, testConfig(t, "s1"), newTestAuthz().authorize)
	waitJetStream(t, s)

	fed, err := s.ConnectFederation()
	must.NoError(t, err)
	defer fed.Close()
	fjs, err := jetstream.New(fed)
	must.NoError(t, err)
	info, err := fjs.AccountInfo(t.Context())
	must.NoError(t, err)
	must.Eq(t, int64(0), info.Limits.MaxStore)
	_, err = fjs.CreateStream(t.Context(), jetstream.StreamConfig{Name: "NONE", Subjects: []string{"none.>"}})
	must.Error(t, err)
}

// The accounts FEDERATION and FEDLINK of a server carry the links of the
// pairs of its region: on eu in a federation of eu, us and ap, FEDERATION
// imports a reset, the flow control and a stream read for each of the 8
// streams of us and ap it mirrors, 24 services, and FEDLINK imports what
// FEDERATION exports for the 8 durables of eu's 4 streams: a reset and the
// flow control each, and a read of each stream, 20 services. One region has
// none: the counts are taken against a server of one region, since the
// system account adds imports of its own.
func TestFederation_LinkAccounts(t *testing.T) {
	ci.Parallel(t)

	counts := func(regions []string) (fed, link int) {
		t.Helper()
		c := federationTestConfig(t, "s1", "eu")
		c.FederationRegions = regions
		s := startServer(t, c, newTestAuthz().authorize)
		waitJetStream(t, s)
		return numServiceImports(t, s, FederationAccountName), numServiceImports(t, s, FederationLinkAccountName)
	}
	baseFed, baseLink := counts([]string{"eu"})
	fed, link := counts([]string{"eu", "us", "ap"})
	must.Eq(t, baseFed+24, fed)
	must.Eq(t, baseLink+20, link)

	// Without the federation there are none either.
	c := testConfig(t, "s2")
	c.FederationRegions = []string{"eu", "us", "ap"}
	s := startServer(t, c, newTestAuthz().authorize)
	waitJetStream(t, s)
	must.Eq(t, baseFed, numServiceImports(t, s, FederationAccountName))
	must.Eq(t, baseLink, numServiceImports(t, s, FederationLinkAccountName))
}

// An unchanged region list returns at once, without the lock of the route
// changes: a reload of the agent's configuration that keeps the list is not
// held up behind a route change that is still running, such as a restart of
// the bus clustered. A new list still waits for it.
func TestFederation_SetRegionsUnchangedSkipsRouteLock(t *testing.T) {
	ci.Parallel(t)
	c := federationTestConfig(t, "s1", "eu")
	c.FederationRegions = []string{"eu", "us"}
	s := startServer(t, c, newTestAuthz().authorize)
	waitJetStream(t, s)

	set := func(regions []string) <-chan error {
		done := make(chan error, 1)
		go func() { done <- s.SetFederationRegions(regions) }()
		return done
	}
	s.routesLock.Lock()
	unchanged, changed := set([]string{"us", "eu", "us"}), set([]string{"eu", "us", "ap"})
	var unchangedErr error
	var waited bool
	select {
	case unchangedErr = <-unchanged:
	case <-time.After(5 * time.Second):
		waited = true
	}
	select {
	case err := <-changed:
		s.routesLock.Unlock()
		t.Fatalf("a new region list did not wait for the route change: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	s.routesLock.Unlock()
	if waited {
		unchangedErr = <-unchanged
	}
	must.NoError(t, <-changed)
	must.False(t, waited, must.Sprint("an unchanged region list waited for the route change"))
	must.NoError(t, unchangedErr)
	must.Eq(t, []string{"ap", "eu", "us"}, s.FederationRegions())
}

// A reload of the options of the embedded server (a route change) keeps the
// account FEDERATION and the stream of it, with its messages.
func TestFederation_AccountSurvivesReload(t *testing.T) {
	ci.Parallel(t)

	var servers []*Server
	var addrs []string
	for i := range 2 {
		c := federationTestConfig(t, fmt.Sprintf("s%d", i+1), "eu")
		c.Clustered = true
		addrs = append(addrs, net.JoinHostPort(c.BindAddr, strconv.Itoa(c.ClusterPort)))
		servers = append(servers, startServer(t, c, newTestAuthz().authorize))
	}
	must.NoError(t, servers[0].SetRoutes(addrs[1:]))
	must.NoError(t, servers[1].SetRoutes(addrs[:1]))
	testutil.WaitForResult(func() (bool, error) {
		for _, s := range servers {
			st, err := s.Status()
			if err != nil {
				return false, err
			}
			if st.JetStream == nil || st.JetStream.MetaLeader == "" || st.JetStream.ClusterSize != 2 {
				return false, fmt.Errorf("%s: JetStream %+v", st.Server, st.JetStream)
			}
		}
		return true, nil
	}, func(err error) { t.Fatal(err) })

	nc, err := servers[1].ConnectFederation()
	must.NoError(t, err)
	defer nc.Close()
	js, err := jetstream.New(nc)
	must.NoError(t, err)
	createStream(t, js, jetstream.StreamConfig{Name: "KEEP", Subjects: []string{"keep.>"}, Replicas: 2})
	// The create returns before the leader of the R2 stream, which may be
	// the other server, brought its interest to the server of nc.
	for range 3 {
		TestPublish(t, servers[1], js, "keep.a", []byte("x"), 0)
	}

	// NATS closes the connections of the server being reloaded; this one
	// reconnects.
	var reconnects atomic.Int32
	conn, err := servers[0].ConnectFederation(nats.ReconnectWait(20*time.Millisecond),
		nats.ReconnectHandler(func(*nats.Conn) { reconnects.Add(1) }))
	must.NoError(t, err)
	defer conn.Close()
	must.NoError(t, servers[0].SetRoutes([]string{addrs[1], "127.0.0.1:1"}))
	testutil.WaitForResult(func() (bool, error) {
		return reconnects.Load() > 0 && conn.IsConnected(),
			fmt.Errorf("%v (%v), %d reconnects", conn.Status(), conn.LastError(), reconnects.Load())
	}, func(err error) { t.Fatal(err) })

	_, err = servers[0].server().LookupAccount(FederationAccountName)
	must.NoError(t, err)
	cjs, err := jetstream.New(conn)
	must.NoError(t, err)
	testutil.WaitForResult(func() (bool, error) {
		st, err := cjs.Stream(t.Context(), "KEEP")
		if err != nil {
			return false, err
		}
		info, err := st.Info(t.Context())
		if err != nil {
			return false, err
		}
		return info.State.Msgs == 3, fmt.Errorf("%d messages", info.State.Msgs)
	}, func(err error) { t.Fatal(err) })
}

// The JetStream domain of a server is fed-<region>, in the accounts of the
// bus and in the configuration of the server.
func TestFederation_Domain(t *testing.T) {
	ci.Parallel(t)
	s := startServer(t, federationTestConfig(t, "s1", "global"), newTestAuthz().authorize)
	waitJetStream(t, s)

	jsz, err := s.server().Jsz(nil)
	must.NoError(t, err)
	must.Eq(t, "fed-global", jsz.Config.Domain)

	for what, connect := range map[string]func(...nats.Option) (*nats.Conn, error){
		"NORCA": s.Connect, "FEDERATION": s.ConnectFederation,
	} {
		nc, err := connect()
		must.NoError(t, err)
		js, err := jetstream.New(nc)
		must.NoError(t, err)
		info, err := js.AccountInfo(t.Context())
		must.NoError(t, err)
		must.Eq(t, "fed-global", info.Domain, must.Sprint(what))
		nc.Close()
	}
}

// With the federation on and the leaf nodes of the change feed off, the leaf
// listener still runs with TLS, and a reload of the TLS configuration reaches
// it: a leaf with a certificate of the new CA completes the handshake, one of
// the old CA does not.
func TestFederation_LeafListenerTLSReload(t *testing.T) {
	ci.Parallel(t)
	oldCA, newCA := newTestCA(t, "old CA"), newTestCA(t, "new CA")

	c := federationTestConfig(t, "s1", "eu")
	must.False(t, c.LeafNodes.Enabled)
	c.ClientTLS = oldCA.serverTLS(oldCA.issue(t, "server.eu.norca"))
	s := startServer(t, c, newTestAuthz().authorize)
	must.Eq(t, c.LeafNodes.Port, mustStatus(t, s).LeafNodePort)

	leafAddr := net.JoinHostPort(c.BindAddr, strconv.Itoa(c.LeafNodes.Port))
	both := x509.NewCertPool()
	both.AddCert(oldCA.cert)
	both.AddCert(newCA.cert)
	dial := func(ca *testCA) error {
		return leafHandshake(t, leafAddr, &tls.Config{
			RootCAs:      both,
			ServerName:   "127.0.0.1",
			Certificates: []tls.Certificate{ca.issue(t, "server.us.norca")},
			MinVersion:   tls.VersionTLS12,
		})
	}
	must.NoError(t, dial(oldCA))
	must.Error(t, dial(newCA))

	must.NoError(t, s.ReloadTLS(newCA.serverTLS(newCA.issue(t, "server.eu.norca")), nil))
	must.NoError(t, dial(newCA), must.Sprint("the leaf listener kept the CA of before the reload"))
	must.Error(t, dial(oldCA), must.Sprint("the leaf listener still trusts the old CA"))
}
