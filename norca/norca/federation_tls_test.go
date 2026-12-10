// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/shoenig/test/must"
)

// federationPeer returns the chain a peer presents: a certificate of the node
// CA for the DNS names, for server and client use, then the node CA.
func federationPeer(p *busPKI, ca *busNodeCA, names ...string) []*x509.Certificate {
	return federationPeerEKU(p, ca, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, names...)
}

// federationPeerEKU is federationPeer with the extended key usages given.
func federationPeerEKU(p *busPKI, ca *busNodeCA, eku []x509.ExtKeyUsage, names ...string) []*x509.Certificate {
	key := p.key()
	cert := p.sign(&x509.Certificate{
		Subject:     pkix.Name{CommonName: names[0]},
		DNSNames:    names,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: eku,
	}, key.Public(), ca.cert, ca.key)
	return []*x509.Certificate{cert, ca.cert}
}

// federationPeerTwoIntermediates returns the chain of a peer whose
// certificate is two intermediates below the cluster CA: a CA of the cluster
// CA, and a node CA of that one.
func federationPeerTwoIntermediates(p *busPKI, names ...string) []*x509.Certificate {
	midKey := p.key()
	mid := &busNodeCA{key: midKey, cert: p.sign(&x509.Certificate{
		Subject: pkix.Name{CommonName: "intermediate CA"}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign,
	}, midKey.Public(), p.ca, p.caKey)}
	nodeKey := p.key()
	node := &busNodeCA{key: nodeKey, cert: p.sign(&x509.Certificate{
		Subject: pkix.Name{CommonName: "node CA below the intermediate"}, IsCA: true, BasicConstraintsValid: true,
		MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign,
	}, nodeKey.Public(), mid.cert, mid.key)}
	return append(federationPeer(p, node, names...), mid.cert)
}

// The hub takes a leaf of a region of the list other than its own, by a
// verified chain of the CA that names server.<region>.norca.
func TestBusFederationTrust_LeafRegion(t *testing.T) {
	ci.Parallel(t)

	p := newBusPKI(t)
	good, stolen := p.nodeCA("node CA 1"), p.nodeCA("node CA 2")
	list := p.distrust(0, stolen)
	trust, err := newBusFederationTrust(p.agent("eu", "server.eu.norca", good, list), 1)
	must.NoError(t, err)
	foreign := newBusPKI(t)
	regions := []string{"eu", "us", "ap"}

	cases := []struct {
		name string
		cs   *tls.ConnectionState
		want string
		err  string
	}{
		{name: "region of the list", cs: &tls.ConnectionState{PeerCertificates: federationPeer(p, good, "server.us.norca")}, want: "us"},
		{name: "own region", cs: &tls.ConnectionState{PeerCertificates: federationPeer(p, good, "server.eu.norca")}, err: "no region"},
		{name: "region not in the list", cs: &tls.ConnectionState{PeerCertificates: federationPeer(p, good, "server.zz.norca")}, err: "no region"},
		{name: "client certificate", cs: &tls.ConnectionState{PeerCertificates: federationPeer(p, good, "client.us.norca")}, err: "no region"},
		{name: "two regions", cs: &tls.ConnectionState{PeerCertificates: federationPeer(p, good, "server.us.norca", "server.ap.norca")}, err: "more than one region"},
		{name: "no certificate", cs: &tls.ConnectionState{}, err: "no certificate"},
		{name: "no TLS", cs: nil, err: "no certificate"},
		{name: "distrusted node CA", cs: &tls.ConnectionState{PeerCertificates: federationPeer(p, stolen, "server.us.norca")}, err: "distrusted CA"},
		{name: "other CA", cs: &tls.ConnectionState{PeerCertificates: federationPeer(foreign, foreign.nodeCA("other"), "server.us.norca")}, err: "unknown authority"},
		// Today's behaviour, as for the routes: a wildcard name, a deeper
		// chain and any key usage are taken. (The listener verifies a client
		// certificate it is given for client use before the grant runs.)
		{name: "wildcard name", cs: &tls.ConnectionState{PeerCertificates: federationPeer(p, good, "*.us.norca")}, want: "us"},
		{name: "two intermediates", cs: &tls.ConnectionState{PeerCertificates: federationPeerTwoIntermediates(p, "server.us.norca")}, want: "us"},
		{name: "server use only", cs: &tls.ConnectionState{PeerCertificates: federationPeerEKU(p, good,
			[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, "server.us.norca")}, want: "us"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := trust.leafRegion(tc.cs, "eu", regions)
			if tc.err != "" {
				must.ErrorContains(t, err, tc.err)
				must.Eq(t, "", got)
				return
			}
			must.NoError(t, err)
			must.Eq(t, tc.want, got)
		})
	}

	// The federation needs the TLS of the RPC.
	_, err = newBusFederationTrust(nil, 1)
	must.Error(t, err)
	_, err = newBusFederationTrust(&config.TLSConfig{}, 1)
	must.Error(t, err)
}

// The TLS of the remote takes the hub only by a verified chain naming
// server.<origin>.norca; it is made once per origin.
func TestBusFederationTrust_RemoteTLS(t *testing.T) {
	ci.Parallel(t)

	p := newBusPKI(t)
	good, stolen := p.nodeCA("node CA 1"), p.nodeCA("node CA 2")
	list := p.distrust(0, stolen)
	trust, err := newBusFederationTrust(p.agent("us", "server.us.norca", good, list), 3)
	must.NoError(t, err)
	must.Eq(t, uint64(3), trust.generation)

	conf := trust.remoteTLS("eu")
	must.True(t, conf == trust.remoteTLS("eu"), must.Sprint("the configuration of an origin is made once"))
	must.True(t, conf != trust.remoteTLS("ap"))
	// The routes dial IP addresses: the chain and the name are checked by
	// VerifyConnection.
	must.True(t, conf.InsecureSkipVerify)
	must.NotNil(t, conf.RootCAs)
	cert, err := conf.GetClientCertificate(&tls.CertificateRequestInfo{})
	must.NoError(t, err)
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	must.NoError(t, err)
	must.SliceContains(t, leaf.DNSNames, "server.us.norca")

	verify := func(certs []*x509.Certificate) error {
		return conf.VerifyConnection(tls.ConnectionState{PeerCertificates: certs})
	}
	must.Nil(t, trust.verified.Load())
	hub := federationPeer(p, good, "server.eu.norca")
	must.NoError(t, verify(hub))
	must.ErrorContains(t, verify(federationPeer(p, good, "server.ap.norca")), "bus federation link")
	must.ErrorContains(t, verify(federationPeer(p, good, "client.eu.norca")), "bus federation link")
	must.ErrorContains(t, verify(federationPeer(p, stolen, "server.eu.norca")), "distrusted CA")
	must.ErrorContains(t, verify(nil), "no certificate")

	// The last hub it verified is kept, for the check of the next
	// generation; the refused ones are not.
	last := trust.verified.Load()
	must.NotNil(t, last)
	must.Eq(t, "eu", last.origin)
	must.Eq(t, uint64(3), last.generation)
	must.True(t, last.cs.PeerCertificates[0].Equal(hub[0]))
	must.NoError(t, trust.hubVerifier("eu")(last.cs))
	must.ErrorContains(t, trust.hubVerifier("ap")(last.cs), "bus federation link")
}

// The grant of a leaf without a token is the federation link, chosen before
// the leaf nodes of the change feed, which are off here; the origin does not
// change it.
func TestServer_BusFederationGrant(t *testing.T) {
	ci.Parallel(t)

	p := newFederationPKI(t)
	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us", "ap"}}
	s := startFederationServer(t, p, "eu", fed)
	must.False(t, s.config.Bus.LeafNodes.Enabled)

	us := &tls.ConnectionState{PeerCertificates: federationPeer(p.busPKI, p.serverCA, "server.us.norca")}
	grant, err := s.busAuthorize(bus.Credentials{Leaf: true, TLS: us})
	must.NoError(t, err)
	must.True(t, grant.Equal(bus.FederationLinkGrant("us", fed.Regions)), must.Sprintf("%+v", grant))
	must.Eq(t, bus.FederationLinkAccountName, grant.Account)

	_, err = s.busAuthorize(bus.Credentials{Leaf: true})
	must.ErrorContains(t, err, "no certificate")
	must.ErrorIs(t, err, bus.ErrFederationLinkRefused)
	// A region the list does not name gets no grant, so no link.
	wrong := &tls.ConnectionState{PeerCertificates: federationPeer(p.busPKI, p.serverCA, "server.sa.norca")}
	refused, err := s.busAuthorize(bus.Credentials{Leaf: true, TLS: wrong})
	must.ErrorContains(t, err, "names no region of the federation")
	must.ErrorIs(t, err, bus.ErrFederationLinkRefused)
	must.Nil(t, refused)
	// A leaf with a token is a reader of the change feed.
	_, err = s.busAuthorize(bus.Credentials{Leaf: true, Token: "secret", TLS: us})
	must.ErrorContains(t, err, "bus.leafnodes")

	cfg := s.GetConfig().Copy()
	cfg.Federation = &config.FederationConfig{Origin: "us", Regions: []string{"ap", "us", "eu"}}
	must.NoError(t, s.Reload(cfg))
	again, err := s.busAuthorize(bus.Credentials{Leaf: true, TLS: us})
	must.NoError(t, err)
	must.True(t, again.Equal(grant), must.Sprint("an origin change changed the grant"))
}

// Without the block or without TLS no leaf gets a federation link. Without
// the block, a leaf without a token is told it needs one, and that a
// federation link needs the block only when it shows a certificate; those
// refusals, and every refusal with the block, are refused federation links
// (bus.ErrFederationLinkRefused), which the bus logs at warning level.
func TestServer_BusFederationGrantRefused(t *testing.T) {
	ci.Parallel(t)

	p := newFederationPKI(t)
	us := &tls.ConnectionState{PeerCertificates: federationPeer(p.busPKI, p.serverCA, "server.us.norca")}

	noBlock, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	_, err := noBlock.busFederationGrant(bus.Credentials{Leaf: true, TLS: us})
	must.ErrorContains(t, err, "a leaf node needs a token")
	must.ErrorContains(t, err, "federation block")
	must.ErrorIs(t, err, bus.ErrFederationLinkRefused)
	_, err = noBlock.busFederationGrant(bus.Credentials{Leaf: true})
	must.EqError(t, err, "a leaf node needs a token")
	must.False(t, errors.Is(err, bus.ErrFederationLinkRefused))

	noTLS, cleanup := TestServer(t, func(c *Config) {
		enableFederation(t, &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us"}})(c)
		c.Region = "eu"
		c.federationLoopsOff = true
	})
	defer cleanup()
	_, err = noTLS.busFederationGrant(bus.Credentials{Leaf: true, TLS: us})
	must.ErrorContains(t, err, "TLS")
	must.ErrorIs(t, err, bus.ErrFederationLinkRefused)
}

// The links of the account FEDERATION form over TLS with the leaf nodes of
// the change feed off: the origin has one incoming link per region, named
// after it, every other region one outgoing link, and no leaf is in NORCA.
func TestFederation_LinksFormWithTLS(t *testing.T) {
	servers := startFederationRegions(t, "eu", "eu", "us", "ap")
	for _, s := range servers {
		must.False(t, s.config.Bus.LeafNodes.Enabled)
	}
	waitFederationTree(t, servers, "eu")

	hub := servers["eu"].bus.FederationLinks()
	must.Len(t, 2, hub)
	must.Eq(t, "ap", hub[0].Region)
	must.Eq(t, "us", hub[1].Region)
	for _, region := range []string{"us", "ap"} {
		links := servers[region].bus.FederationLinks()
		must.Len(t, 1, links)
		must.True(t, links[0].Outgoing)
		must.Eq(t, "eu", links[0].Region)
		must.Eq(t, servers["eu"].config.NodeName+".eu", links[0].Server)
		must.Eq(t, federationLeafAddr(servers["eu"]), links[0].Address)
	}
	// Every federation leaf of a server is a link, and no CDC leaf.
	for region, s := range servers {
		st, err := s.busStatus()
		must.NoError(t, err)
		must.Len(t, len(s.bus.FederationLinks()), st.FederationLinks, must.Sprintf("links of %s", region))
		must.Zero(t, st.Connections.Leaves, must.Sprintf("CDC leaves of %s", region))
	}
}

// A pass of the remote loop with nothing changed reloads nothing: the link
// and the clients of the bus stay. A TLS reload gives the remote the
// configuration of a new generation for its next dial, and the link stays.
func TestFederation_RemoteLoopDoesNotReload(t *testing.T) {
	servers := startFederationRegions(t, "eu", "eu", "us", "ap")
	waitFederationTree(t, servers, "eu")
	eu, us := servers["eu"], servers["us"]

	hubSide := federationLinkID(t, eu, "us")
	spokeSide := federationLinkID(t, us, "eu")
	nc, err := us.bus.Connect()
	must.NoError(t, err)
	defer nc.Close()
	must.NoError(t, nc.Flush())

	for range 5 {
		us.signalFederationRemote()
		time.Sleep(200 * time.Millisecond)
	}
	time.Sleep(3 * time.Second)
	must.NoError(t, nc.Flush())
	must.Eq(t, uint64(0), nc.Stats().Reconnects)
	must.Eq(t, hubSide, federationLinkID(t, eu, "us"))
	must.Eq(t, spokeSide, federationLinkID(t, us, "eu"))

	before := us.bus.FederationRemote()
	must.NotNil(t, before)
	generation := us.busFedTrust.Load().generation
	must.Eq(t, generation, before.TLSGeneration)

	must.NoError(t, us.reloadBusTLS(us.config.TLSConfig))
	must.Eq(t, generation+1, us.busFedTrust.Load().generation)
	waitFederation(t, func() error {
		after := us.bus.FederationRemote()
		if after == nil || after.TLSGeneration != generation+1 {
			return fmt.Errorf("the remote has not the new TLS generation: %+v", after)
		}
		if after.TLS == before.TLS {
			return fmt.Errorf("the remote kept the TLS configuration of before")
		}
		// The hub of the open link was checked by the new trust, which took
		// it: no later pass checks it again.
		if hub := us.busFedTrust.Load().verified.Load(); hub == nil || hub.generation != generation+1 {
			return fmt.Errorf("the hub of the link is not recorded as checked by the new trust: %+v", hub)
		}
		return nil
	})
	// The remote of the new generation is used by the next dial: the link
	// stays as it is.
	time.Sleep(3 * time.Second)
	must.Eq(t, hubSide, federationLinkID(t, eu, "us"))
	must.Eq(t, spokeSide, federationLinkID(t, us, "eu"))
}

// A reload of the hub that drops a region from the list reaches Revalidate
// at once: the link of the dropped region is closed and stays closed, the
// other one is closed for its changed grant and comes back.
func TestFederation_ReloadRevalidatesLinks(t *testing.T) {
	servers := startFederationRegions(t, "eu", "eu", "us", "ap")
	waitFederationTree(t, servers, "eu")
	eu := servers["eu"]
	// The revalidate loop checks every connection at its first tick, after
	// busRevalidateInterval, then only on a change of the ACL objects or
	// nodes, or every busRevalidateFullInterval: the reload comes after the
	// first tick, so that only the reload can close the links in time.
	time.Sleep(busRevalidateInterval + 2*time.Second)
	usLink := federationLinkID(t, eu, "us")

	cfg := eu.GetConfig().Copy()
	cfg.Federation = &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us"}}
	must.NoError(t, eu.Reload(cfg))

	deadline := time.Now().Add(15 * time.Second)
	for {
		links := eu.bus.FederationLinks()
		if len(links) == 1 && links[0].Region == "us" && links[0].ID != usLink {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("links of eu after the reload: %+v", links)
		}
		time.Sleep(200 * time.Millisecond)
	}
	time.Sleep(3 * time.Second)
	regions, err := federationLinkRegions(eu, false)
	must.NoError(t, err)
	must.Eq(t, []string{"us"}, regions)
	must.SliceEmpty(t, servers["ap"].bus.FederationLinks())
}

// startFederationLeaf starts a NATS server that dials addr as a leaf node of
// its account FEDERATION, over TLS with a client certificate for dnsName
// (none when it is empty).
func startFederationLeaf(t *testing.T, p *federationPKI, addr, dnsName string) *natsserver.Server {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(p.ca)
	tlsConf := &tls.Config{RootCAs: pool, ServerName: "server.eu.norca", MinVersion: tls.VersionTLS12}
	if dnsName != "" {
		agent := p.agentTLS(dnsName)
		pair, err := tls.LoadX509KeyPair(agent.CertFile, agent.KeyFile)
		must.NoError(t, err)
		tlsConf.Certificates = []tls.Certificate{pair}
	}
	u, err := url.Parse("nats-leaf://" + addr)
	must.NoError(t, err)
	ns, err := natsserver.NewServer(&natsserver.Options{
		ServerName: fmt.Sprintf("leaf-%s-%d", dnsName, time.Now().UnixNano()),
		Host:       "127.0.0.1",
		Port:       -1,
		StoreDir:   t.TempDir(),
		NoSigs:     true,
		Accounts:   []*natsserver.Account{natsserver.NewAccount(bus.FederationLinkAccountName)},
		LeafNode: natsserver.LeafNodeOpts{
			ReconnectInterval: 200 * time.Millisecond,
			Remotes: []*natsserver.RemoteLeafOpts{{
				LocalAccount: bus.FederationLinkAccountName,
				URLs:         []*url.URL{u},
				TLS:          true,
				TLSConfig:    tlsConf,
				TLSTimeout:   5,
			}},
		},
	})
	must.NoError(t, err)
	go ns.Start()
	t.Cleanup(func() {
		ns.Shutdown()
		ns.WaitForShutdown()
	})
	must.True(t, ns.ReadyForConnections(10*time.Second))
	return ns
}

// The hub refuses a leaf with the certificate of its own region, of a region
// not in the list, or without a certificate; one of a region of the list
// from the same CA is taken.
func TestFederation_RefusedLeaves(t *testing.T) {
	p := newFederationPKI(t)
	eu := startFederationServer(t, p, "eu",
		&config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us", "ap"}})
	addr := federationLeafAddr(eu)

	refused := map[string]*natsserver.Server{
		"own region":             startFederationLeaf(t, p, addr, "server.eu.norca"),
		"region not in the list": startFederationLeaf(t, p, addr, "server.zz.norca"),
		"no certificate":         startFederationLeaf(t, p, addr, ""),
	}
	time.Sleep(5 * time.Second)
	for name, leaf := range refused {
		must.Eq(t, 0, leaf.NumLeafNodes(), must.Sprint(name))
	}
	must.SliceEmpty(t, eu.bus.FederationLinks())

	// The positive control: a region of the list.
	good := startFederationLeaf(t, p, addr, "server.us.norca")
	waitFederation(t, func() error {
		regions, err := federationLinkRegions(eu, false)
		if err != nil {
			return err
		}
		if good.NumLeafNodes() != 1 || len(regions) != 1 || regions[0] != "us" {
			return fmt.Errorf("%d leaf connections of the leaf, links of eu %v", good.NumLeafNodes(), regions)
		}
		return nil
	})
	for name, leaf := range refused {
		must.Eq(t, 0, leaf.NumLeafNodes(), must.Sprint(name))
	}
}

// A spoke whose origin servers point at a server of another region gets no
// link: the certificate of the hub must name server.<origin>.norca. The
// same spoke pointed at the origin links.
func TestFederation_SpokeRefusesWrongHub(t *testing.T) {
	p := newFederationPKI(t)
	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us", "ap"}}
	eu := startFederationServer(t, p, "eu", fed)
	ap := startFederationServer(t, p, "ap", fed)
	wrong := fed.Copy()
	wrong.OriginServers = []string{federationLeafAddr(ap)}
	us := startFederationServer(t, p, "us", wrong)

	waitFederation(t, func() error {
		if r := us.bus.FederationRemote(); r == nil || len(r.URLs) != 1 || r.URLs[0] != federationLeafAddr(ap) {
			return fmt.Errorf("remote of us: %+v", r)
		}
		return nil
	})
	time.Sleep(5 * time.Second)
	must.SliceEmpty(t, us.bus.FederationLinks())
	must.SliceEmpty(t, ap.bus.FederationLinks())

	// The positive control: the origin servers point at eu, in the URL form
	// the block takes too.
	cfg := us.GetConfig().Copy()
	right := fed.Copy()
	right.OriginServers = []string{config.LeafURLScheme + federationLeafAddr(eu)}
	cfg.Federation = right
	must.NoError(t, us.Reload(cfg))
	waitFederationTree(t, map[string]*Server{"eu": eu, "us": us}, "eu")
	must.SliceEmpty(t, ap.bus.FederationLinks())
}

// A spoke whose TLS reload distrusts the CA of the hub of its open link drops
// the link, and does not take the hub again: NATS gives the remote the new
// configuration for the next dial only and would keep the link.
func TestFederation_SpokeDropsDistrustedHub(t *testing.T) {
	p := newFederationPKI(t)
	hubCA, other := p.nodeCA("hub CA"), p.nodeCA("other CA")
	list := p.distrust(0, other)
	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us"}}
	eu := startFederationServerTLS(t, "eu", fed, p.agent("hub", "server.eu.norca", hubCA, ""))
	spoke := fed.Copy()
	spoke.OriginServers = []string{config.LeafURLScheme + federationLeafAddr(eu)}
	usTLS := p.agent("spoke", "server.us.norca", p.serverCA, list)
	us := startFederationServerTLS(t, "us", spoke, usTLS)
	waitFederationTree(t, map[string]*Server{"eu": eu, "us": us}, "eu")
	generation := us.busFedTrust.Load().generation

	// The spoke distrusts the CA of the hub, and reloads its TLS.
	p.distrust(1, hubCA)
	must.NoError(t, us.reloadBusTLS(usTLS))
	noLinks := func() error {
		if links := us.bus.FederationLinks(); len(links) > 0 {
			return fmt.Errorf("links of us: %+v", links)
		}
		if links := eu.bus.FederationLinks(); len(links) > 0 {
			return fmt.Errorf("links of eu: %+v", links)
		}
		return nil
	}
	waitFederation(t, noLinks)

	// The remote stays, with the new generation, and its dials are refused.
	remote := us.bus.FederationRemote()
	must.NotNil(t, remote)
	must.Eq(t, generation+1, remote.TLSGeneration)
	time.Sleep(5 * time.Second)
	must.NoError(t, noLinks())
}
