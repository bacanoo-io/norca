// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/serf/serf"
	"github.com/nats-io/nats.go"
	"github.com/shoenig/test/must"
)

func TestFederationGrantChanged(t *testing.T) {
	ci.Parallel(t)

	base := &config.FederationConfig{
		Origin:        "eu",
		Regions:       []string{"eu", "us"},
		OriginServers: []string{"10.0.0.1:4652"},
		Labels:        map[string]string{"a": "b"},
		Weight:        1,
		AllowedKinds:  []string{"x"},
	}
	cases := []struct {
		name string
		edit func(f *config.FederationConfig)
		want bool
	}{
		{"origin", func(f *config.FederationConfig) { f.Origin = "us" }, false},
		{"origin servers", func(f *config.FederationConfig) { f.OriginServers = nil }, false},
		{"labels", func(f *config.FederationConfig) { f.Labels = nil }, false},
		{"weight", func(f *config.FederationConfig) { f.Weight = 9 }, false},
		{"allowed kinds", func(f *config.FederationConfig) { f.AllowedKinds = nil }, false},
		{"region order", func(f *config.FederationConfig) { f.Regions = []string{"us", "eu"} }, false},
		{"region added", func(f *config.FederationConfig) { f.Regions = []string{"eu", "us", "ap"} }, true},
		{"region replaced", func(f *config.FederationConfig) { f.Regions = []string{"eu", "ap"} }, true},
		{"region removed", func(f *config.FederationConfig) { f.Regions = []string{"eu"} }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nf := base.Copy()
			tc.edit(nf)
			must.Eq(t, tc.want, federationGrantChanged(base, nf))
		})
	}
}

func TestServer_ReloadFederation(t *testing.T) {
	ci.Parallel(t)

	// The loops are off: they would drain the signal channels this test counts.
	enable := enableFederation(t, &config.FederationConfig{
		Origin:  "eu",
		Regions: []string{"eu"},
	})
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.federationLoopsOff = true
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	must.Eq(t, "eu", s.federationConfig().Origin)
	// A copy: changing it does not change the server.
	s.federationConfig().Regions[0] = "zz"
	must.Eq(t, []string{"eu"}, s.federationConfig().Regions)

	cfg := s.GetConfig().Copy()
	cfg.Federation = &config.FederationConfig{
		Origin:  "eu",
		Regions: []string{"eu", "us"},
		Labels:  map[string]string{"tier": "gold"},
		Weight:  7,
	}
	must.NoError(t, s.Reload(cfg))
	got := s.federationConfig()
	must.Eq(t, []string{"eu", "us"}, got.Regions)
	must.Eq(t, map[string]string{"tier": "gold"}, got.Labels)
	must.Eq(t, 7, got.Weight)
	must.Eq(t, 1, len(s.federation.reconcile))
	must.Eq(t, 1, len(s.federation.remote))

	// A second signal on a full channel does not block.
	s.signalFederationReconcile()
	s.signalFederationRemote()

	// Removing the block is a restart matter: nothing changes.
	cfg = s.GetConfig().Copy()
	cfg.Federation = nil
	must.NoError(t, s.Reload(cfg))
	must.Eq(t, []string{"eu", "us"}, s.federationConfig().Regions)
}

func TestServer_ReloadFederation_NoBlock(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, enableBus(t))
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	must.Nil(t, s.federationConfig())

	cfg := s.GetConfig().Copy()
	cfg.Federation = &config.FederationConfig{Origin: "eu", Regions: []string{"eu"}}
	must.NoError(t, s.Reload(cfg))
	must.Nil(t, s.federationConfig())
	must.Eq(t, 0, len(s.federation.reconcile))
	must.Eq(t, 0, len(s.federation.remote))
}

// A region list the bus failed to take is taken by the next reload, also one
// with the same block: the grant of the links follows the block at once, so
// the accounts of the bus must not stay on the old list.
func TestServer_ReloadFederation_RetriesBusRegions(t *testing.T) {
	ci.Parallel(t)

	enable := enableFederation(t, &config.FederationConfig{Origin: "eu", Regions: []string{"eu"}})
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.federationLoopsOff = true
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	must.Eq(t, []string{"eu"}, s.bus.FederationRegions())

	// The first call fails, the later ones reach the bus.
	injected := errors.New("injected failure of the bus")
	var calls [][]string
	s.federation.l.Lock()
	s.federation.setBusRegions = func(regions []string) error {
		calls = append(calls, slices.Clone(regions))
		if len(calls) == 1 {
			return injected
		}
		return s.bus.SetFederationRegions(regions)
	}
	s.federation.l.Unlock()

	cfg := s.GetConfig().Copy()
	cfg.Federation = &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us"}}
	err := s.Reload(cfg)
	must.ErrorContains(t, err, injected.Error())
	must.Eq(t, []string{"eu", "us"}, s.federationConfig().Regions)
	must.Eq(t, []string{"eu"}, s.bus.FederationRegions())

	// The same block again: the grant does not change, the bus takes the list.
	must.NoError(t, s.Reload(cfg.Copy()))
	must.Eq(t, []string{"eu", "us"}, s.bus.FederationRegions())
	must.Eq(t, [][]string{{"eu", "us"}, {"eu", "us"}}, calls)
}

// A region list the bus failed to take on a reload is taken by the next pass
// of the remote loop, without another reload: until then the accounts of the
// bus would stay on the old list while the links are granted by the new one.
// A pass that finds the bus on the list of the block changes nothing.
func TestServer_FederationRemoteLoopRetriesBusRegions(t *testing.T) {
	ci.Parallel(t)

	enable := enableFederation(t, &config.FederationConfig{Origin: "eu", Regions: []string{"eu"}})
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.Region = "eu"
		// The loops are off: the test runs the passes of the remote loop.
		c.federationLoopsOff = true
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	must.Eq(t, []string{"eu"}, s.bus.FederationRegions())

	// The first call fails, the later ones reach the bus.
	injected := errors.New("injected failure of the bus")
	var calls [][]string
	s.federation.l.Lock()
	s.federation.setBusRegions = func(regions []string) error {
		calls = append(calls, slices.Clone(regions))
		if len(calls) == 1 {
			return injected
		}
		return s.bus.SetFederationRegions(regions)
	}
	s.federation.l.Unlock()

	cfg := s.GetConfig().Copy()
	cfg.Federation = &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us"}}
	must.ErrorContains(t, s.Reload(cfg), injected.Error())
	must.Eq(t, []string{"eu"}, s.bus.FederationRegions())

	// One pass of the remote loop gives the bus the list of the block.
	s.updateFederationRemote()
	must.Eq(t, []string{"eu", "us"}, s.bus.FederationRegions(), must.Sprint("the remote loop did not retry the region list"))

	// A client of the bus connected now stays connected over further passes:
	// the same set reloads nothing.
	var disconnects atomic.Int32
	nc, err := s.bus.ConnectFederation(nats.DisconnectErrHandler(func(*nats.Conn, error) { disconnects.Add(1) }))
	must.NoError(t, err)
	defer nc.Close()
	for range 3 {
		s.updateFederationRemote()
	}
	must.NoError(t, nc.Flush())
	must.Eq(t, 0, disconnects.Load(), must.Sprint("a pass with the same region list reloaded the bus"))
	must.Eq(t, []string{"eu", "us"}, s.bus.FederationRegions())
	for _, call := range calls {
		must.Eq(t, []string{"eu", "us"}, call)
	}
}

// federationWait is how long a test waits for the links of a federation: a
// link that NATS closed for a loop or a permission violation is dialed again
// only after 30 s.
const federationWait = 3 * time.Minute

// waitFederation calls check every 200 ms until it returns nil, and fails the
// test with its last error after federationWait.
func waitFederation(t *testing.T, check func() error) {
	t.Helper()
	deadline := time.Now().Add(federationWait)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// waitFederationPasses signals the reconcile loop of the server n times and
// waits each time for a pass that started after the signal: the count of
// passes grows by two, since a pass under way when the signal came may have
// missed it, and the next pass comes on the signal or the 1 s tick.
func waitFederationPasses(t *testing.T, s *Server, n int) {
	t.Helper()
	for range n {
		before := s.federation.passes.Load()
		s.signalFederationReconcile()
		waitFederation(t, func() error {
			if got := s.federation.passes.Load(); got < before+2 {
				return fmt.Errorf("%s: %d passes, want %d", s.config.NodeName, got, before+2)
			}
			return nil
		})
	}
}

// federationPKI is the PKI of a federation test: the certificates of the
// servers of every region come from one node CA.
type federationPKI struct {
	*busPKI
	serverCA *busNodeCA
}

func newFederationPKI(t *testing.T) *federationPKI {
	p := newBusPKI(t)
	return &federationPKI{busPKI: p, serverCA: p.nodeCA("node CA")}
}

// agentTLS returns the TLS configuration of an agent whose certificate names
// dnsName, e.g. server.<region>.norca.
func (p *federationPKI) agentTLS(dnsName string) *config.TLSConfig {
	return p.agent(fmt.Sprintf("agent-%d", p.serial+1), dnsName, p.serverCA, "")
}

// startFederationServer starts an ACL server of the region with TLS (the
// certificate of server.<region>.norca) and the federation block, and waits
// for its leader. The leaf nodes of the change feed stay off. opts change the
// configuration last.
func startFederationServer(t *testing.T, p *federationPKI, region string, fed *config.FederationConfig, opts ...func(*Config)) *Server {
	t.Helper()
	return startFederationServerTLS(t, region, fed, p.agentTLS("server."+region+".norca"), opts...)
}

// startFederationServerTLS is startFederationServer with the TLS
// configuration given.
func startFederationServerTLS(t *testing.T, region string, fed *config.FederationConfig, tlsConf *config.TLSConfig, opts ...func(*Config)) *Server {
	t.Helper()
	enable := enableFederation(t, fed.Copy())
	s, _, cleanup := TestACLServer(t, func(c *Config) {
		enable(c)
		c.Region = region
		c.AuthoritativeRegion = region
		c.TLSConfig = tlsConf
		for _, opt := range opts {
			opt(c)
		}
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	return s
}

// startFederationRegions starts one server per region, all with the block
// {origin, regions} and certificates of one CA, joined in Serf, and returns
// them by region.
func startFederationRegions(t *testing.T, origin string, regions ...string) map[string]*Server {
	t.Helper()
	return startFederationRegionsPKI(t, newFederationPKI(t), origin, regions...)
}

// startFederationRegionsPKI is startFederationRegions with the certificates
// of p, so a test can start more servers of the same federation.
func startFederationRegionsPKI(t *testing.T, p *federationPKI, origin string, regions ...string) map[string]*Server {
	t.Helper()
	lists := make(map[string][]string, len(regions))
	for _, region := range regions {
		lists[region] = regions
	}
	return startFederationRegionLists(t, p, origin, lists)
}

// startFederationRegionLists starts one server per region of lists, each with
// the block {origin, its own list} and certificates of p, joined in Serf, and
// returns them by region. The lists may differ, as while a region-list change
// reaches one region after the other.
func startFederationRegionLists(t *testing.T, p *federationPKI, origin string, lists map[string][]string) map[string]*Server {
	t.Helper()
	return startFederationRegionListsOpts(t, p, origin, lists)
}

// startFederationRegionListsOpts is startFederationRegionLists with opts,
// which change the configuration of every server last. The origin starts
// first, then the other regions in order.
func startFederationRegionListsOpts(t *testing.T, p *federationPKI, origin string, lists map[string][]string, opts ...func(*Config)) map[string]*Server {
	t.Helper()
	regions := slices.SortedFunc(maps.Keys(lists), func(a, b string) int {
		switch {
		case a == b:
			return 0
		case a == origin:
			return -1
		case b == origin:
			return 1
		}
		return strings.Compare(a, b)
	})
	servers := make(map[string]*Server, len(regions))
	ordered := make([]*Server, 0, len(regions))
	for _, region := range regions {
		fed := &config.FederationConfig{Origin: origin, Regions: slices.Clone(lists[region])}
		s := startFederationServer(t, p, region, fed, opts...)
		servers[region] = s
		ordered = append(ordered, s)
	}
	TestJoin(t, ordered...)
	return servers
}

// federationLogs are the logs of the servers of a federation test, by region.
type federationLogs map[string]*syncBuffer

// newFederationLogs returns empty logs for the regions.
func newFederationLogs(regions ...string) federationLogs {
	logs := make(federationLogs, len(regions))
	for _, region := range regions {
		logs[region] = &syncBuffer{}
	}
	return logs
}

// capture is an option of startFederationRegionListsOpts: the server of a
// region logs at debug level to the region's log.
func (l federationLogs) capture(c *Config) {
	c.Logger = hclog.NewInterceptLogger(&hclog.LoggerOptions{
		Name: "server." + c.Region, Level: hclog.Debug, Output: l[c.Region],
	})
}

// lines returns the lines of the region's log that contain every one of the
// parts.
func (l federationLogs) lines(region string, parts ...string) []string {
	return l.linesSince(region, 0, parts...)
}

// mark is the length of the region's log so far, for linesSince.
func (l federationLogs) mark(region string) int {
	return len(l[region].String())
}

// linesSince returns the lines of the region's log written after mark that
// contain every one of the parts.
func (l federationLogs) linesSince(region string, mark int, parts ...string) []string {
	var out []string
	for line := range strings.SplitSeq(l[region].String()[mark:], "\n") {
		if !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(line, p) }) {
			out = append(out, line)
		}
	}
	return out
}

// mustNoLinkViolation fails the test when a server of the logs closed a
// federation link for a permission violation, or was told it broke one: the
// link would be closed and dialed again only after 30 s. A refused
// authentication, of a region the list does not name, is not one.
func (l federationLogs) mustNoLinkViolation(t *testing.T) {
	t.Helper()
	for _, region := range slices.Sorted(maps.Keys(l)) {
		var found []string
		for _, part := range []string{"Permissions Violation", "Subscription Violation", "Publish Violation"} {
			found = append(found, l.lines(region, part)...)
		}
		must.SliceEmpty(t, found, must.Sprintf("permission violations in the log of %s", region))
	}
}

// federationLeafAddr is the address of the leaf listener of a server.
func federationLeafAddr(s *Server) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(s.config.Bus.LeafNodes.Port))
}

// federationLinkRegions returns the regions of the links of a server, sorted,
// and an error when one of them does not go in the direction given.
func federationLinkRegions(s *Server, outgoing bool) ([]string, error) {
	var regions []string
	for _, l := range s.bus.FederationLinks() {
		if l.Outgoing != outgoing {
			return nil, fmt.Errorf("%s: link of %q has outgoing=%v", s.config.NodeName, l.Region, l.Outgoing)
		}
		regions = append(regions, l.Region)
	}
	return regions, nil
}

// waitFederationTree waits until the origin has an incoming link of every
// other region, and every other region one outgoing link to the origin.
func waitFederationTree(t *testing.T, servers map[string]*Server, origin string) {
	t.Helper()
	var spokes []string
	for region := range servers {
		if region != origin {
			spokes = append(spokes, region)
		}
	}
	slices.Sort(spokes)
	waitFederation(t, func() error {
		got, err := federationLinkRegions(servers[origin], false)
		if err != nil {
			return err
		}
		if !slices.Equal(got, spokes) {
			return fmt.Errorf("links of the origin %s: %v, want %v", origin, got, spokes)
		}
		for _, region := range spokes {
			got, err := federationLinkRegions(servers[region], true)
			if err != nil {
				return err
			}
			if !slices.Equal(got, []string{origin}) {
				return fmt.Errorf("links of %s: %v, want [%s]", region, got, origin)
			}
		}
		return nil
	})
}

// federationLinkID is the connection ID of the link of the region on the
// server.
func federationLinkID(t *testing.T, s *Server, region string) uint64 {
	t.Helper()
	for _, l := range s.bus.FederationLinks() {
		if l.Region == region {
			return l.ID
		}
	}
	t.Fatalf("%s has no federation link of %s", s.config.NodeName, region)
	return 0
}

// The remote of a region connects to the servers of the origin: the failed
// ones stay in the list, the ones that left or have no valid leaf port
// don't, and the origin (or a region without the block) has no remote.
func TestFederationRemoteURLs_KeepsFailedMembers(t *testing.T) {
	ci.Parallel(t)

	member := func(name, region, ip string, status serf.MemberStatus) serf.Member {
		return serf.Member{
			Name:   name,
			Addr:   net.ParseIP(ip),
			Status: status,
			Tags:   map[string]string{"role": "nomad", "region": region, "bus_leaf": "4652"},
		}
	}
	members := []serf.Member{
		member("eu-2", "eu", "10.0.0.2", serf.StatusFailed),
		member("eu-1", "eu", "10.0.0.1", serf.StatusAlive),
		member("eu-3", "eu", "10.0.0.3", serf.StatusLeft),
		member("us-1", "us", "10.0.1.1", serf.StatusAlive),
		{Name: "eu-4", Addr: net.ParseIP("10.0.0.4"), Status: serf.StatusAlive,
			Tags: map[string]string{"role": "nomad", "region": "eu"}}, // no leaf port
		{Name: "eu-5", Addr: net.ParseIP("10.0.0.5"), Status: serf.StatusAlive,
			Tags: map[string]string{"role": "client", "region": "eu", "bus_leaf": "4652"}},
		member("eu-6", "eu", "fd00::6", serf.StatusAlive),
		{Name: "eu-7", Addr: net.ParseIP("10.0.0.7"), Status: serf.StatusAlive,
			Tags: map[string]string{"role": "nomad", "region": "eu", "bus_leaf": "abc"}},
		{Name: "eu-8", Addr: net.ParseIP("10.0.0.8"), Status: serf.StatusAlive,
			Tags: map[string]string{"role": "nomad", "region": "eu", "bus_leaf": "0"}},
		{Name: "eu-9", Addr: net.ParseIP("10.0.0.10"), Status: serf.StatusAlive,
			Tags: map[string]string{"role": "nomad", "region": "eu", "bus_leaf": "99999"}},
	}
	cfg := &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us"}}

	must.Eq(t, []string{"10.0.0.1:4652", "10.0.0.2:4652", "[fd00::6]:4652"},
		federationRemoteURLs(cfg, "us", members))
	must.SliceEmpty(t, federationRemoteURLs(cfg, "eu", members))
	must.SliceEmpty(t, federationRemoteURLs(nil, "us", members))

	cfg.OriginServers = []string{"10.0.0.9:4652"}
	must.Eq(t, []string{"10.0.0.9:4652"}, federationRemoteURLs(cfg, "us", members))
	must.SliceEmpty(t, federationRemoteURLs(cfg, "eu", members))

	// The URL form of the block is taken without its scheme, which the
	// remote of the bus adds.
	cfg.OriginServers = []string{"nats-leaf://eu.example.com:4652", "10.0.0.9:4652"}
	must.Eq(t, []string{"10.0.0.9:4652", "eu.example.com:4652"}, federationRemoteURLs(cfg, "us", members))
	cfg.OriginServers = []string{"nats-leaf://[::1]:4652"}
	must.Eq(t, []string{"[::1]:4652"}, federationRemoteURLs(cfg, "us", members))

	// An address given twice, in the URL form and as host:port or repeated,
	// is in the list once: the list compares equal to the remote of the bus,
	// whose URLs are deduplicated, so the hub of the open link is checked
	// again on a TLS reload (recheckFederationHub).
	cfg.OriginServers = []string{"10.0.0.9:4652", "nats-leaf://10.0.0.9:4652", "eu.example.com:4652", "eu.example.com:4652"}
	must.Eq(t, []string{"10.0.0.9:4652", "eu.example.com:4652"}, federationRemoteURLs(cfg, "us", members))
}
