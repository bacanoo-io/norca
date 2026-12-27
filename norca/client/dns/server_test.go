// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package dns

import (
	"fmt"
	"maps"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/discovery"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/miekg/dns"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// fakeCatalog answers ServiceRegistration.GetService from memory. Blocking
// queries wait until the index changes or their wait time passes.
type fakeCatalog struct {
	lock    sync.Mutex
	index   uint64
	regions map[string][]*structs.ServiceRegistration

	// asked records the regions the lookups were sent to.
	asked map[string]bool
}

func newFakeCatalog() *fakeCatalog {
	return &fakeCatalog{index: 1, regions: make(map[string][]*structs.ServiceRegistration), asked: make(map[string]bool)}
}

// askedRegions returns the regions the lookups were sent to.
func (f *fakeCatalog) askedRegions() map[string]bool {
	f.lock.Lock()
	defer f.lock.Unlock()
	return maps.Clone(f.asked)
}

func (f *fakeCatalog) set(region string, regs ...*structs.ServiceRegistration) {
	f.lock.Lock()
	defer f.lock.Unlock()
	f.index++
	f.regions[region] = regs
}

func (f *fakeCatalog) rpc(_ string, args, reply any) error {
	req := args.(*structs.ServiceRegistrationByNameRequest)
	resp := reply.(*structs.ServiceRegistrationByNameResponse)

	deadline := time.Now().Add(req.MaxQueryTime)
	for {
		f.lock.Lock()
		if req.MinQueryIndex < f.index || time.Now().After(deadline) {
			break
		}
		f.lock.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	defer f.lock.Unlock()

	f.asked[req.Region] = true
	for _, reg := range f.regions[req.Region] {
		same := reg.ServiceName == req.ServiceName && reg.Namespace == req.Namespace
		if req.IgnoreCase {
			same = strings.EqualFold(reg.ServiceName, req.ServiceName) && strings.EqualFold(reg.Namespace, req.Namespace)
		}
		if same {
			resp.Services = append(resp.Services, reg.Copy())
		}
	}
	resp.Discovery = structs.EffectiveDiscovery(resp.Services)
	resp.Index = f.index
	return nil
}

func instance(id, ns, name, address string, port int) *structs.ServiceRegistration {
	return &structs.ServiceRegistration{
		ID: id, ServiceName: name, Namespace: ns, Datacenter: "dc1",
		Address: address, Port: port, Ready: true, Health: structs.ServiceHealthPassing,
	}
}

// The system picks a free UDP port; its number may be in use over TCP.
func TestListen_SystemPort(t *testing.T) {
	var held []net.Listener
	t.Cleanup(func() {
		for _, ln := range held {
			ln.Close()
		}
	})
	for range 1000 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		must.NoError(t, err)
		held = append(held, ln)
	}
	for range 300 {
		pc, ln, err := listen("127.0.0.1:0")
		must.NoError(t, err)
		must.Eq(t, pc.LocalAddr().String(), ln.Addr().String())
		pc.Close()
		ln.Close()
	}

	// a port of the configuration is not replaced
	_, _, err := listen(held[0].Addr().String())
	must.ErrorContains(t, err, "failed to listen on tcp "+held[0].Addr().String())
}

type testServer struct {
	*Server
	catalog *fakeCatalog
	cache   *discovery.Cache
}

func newTestServer(t *testing.T, cfg Config, local structs.Topology) *testServer {
	t.Helper()
	catalog := newFakeCatalog()
	cache := discovery.NewOpenCache(testlog.HCLogger(t), catalog.rpc, func() string { return "" })
	resolver := discovery.NewResolver(cache, func() structs.Topology { return local })

	if cfg.Bind == "" {
		cfg.Bind = "127.0.0.1:0"
	}
	if cfg.Domain == "" {
		cfg.Domain = "norca"
	}
	if cfg.TTL == 0 {
		cfg.TTL = 5 * time.Second
	}
	if cfg.Region == "" {
		cfg.Region = local.Region
	}
	srv, err := New(testlog.HCLogger(t), cfg, resolver)
	must.NoError(t, err)
	t.Cleanup(func() {
		srv.Shutdown()
		cache.Stop()
	})
	return &testServer{Server: srv, catalog: catalog, cache: cache}
}

func (s *testServer) query(t *testing.T, name string, qtype uint16) *dns.Msg {
	t.Helper()
	return s.exchange(t, "udp", name, qtype)
}

func (s *testServer) exchange(t *testing.T, network, name string, qtype uint16) *dns.Msg {
	t.Helper()
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(name), qtype)
	c := &dns.Client{Net: network, Timeout: 5 * time.Second}
	resp, _, err := c.Exchange(m, s.Addr())
	must.NoError(t, err)
	return resp
}

func answers(m *dns.Msg) []string {
	var out []string
	for _, rr := range m.Answer {
		switch r := rr.(type) {
		case *dns.A:
			out = append(out, r.A.String())
		case *dns.AAAA:
			out = append(out, r.AAAA.String())
		case *dns.CNAME:
			out = append(out, "cname:"+r.Target)
		case *dns.SRV:
			out = append(out, fmt.Sprintf("%s:%d", r.Target, r.Port))
		}
	}
	sort.Strings(out)
	return out
}

// TestDNS_AliasRecords checks the answers for external services that are DNS
// aliases: one CNAME record, and none when instances have IP addresses.
func TestDNS_AliasRecords(t *testing.T) {
	ci.Parallel(t)

	s := newTestServer(t, Config{}, structs.Topology{Region: "eu", Datacenter: "dc1"})

	alias := func(id, name, target string) *structs.ServiceRegistration {
		reg := instance(id, "default", name, target, 0)
		reg.External = &structs.ServiceExternal{Kind: structs.ExternalServiceKindAlias}
		return reg
	}
	s.catalog.set("eu",
		alias("a1", "billing-db", "billing.example.com"),
		alias("a2", "billing-db", "billing-replica.example.com"),
		alias("m1", "mixed", "mixed.example.com"),
		instance("m2", "default", "mixed", "10.0.0.9", 80),
	)

	for i := 0; i < 5; i++ {
		got := answers(s.query(t, "billing-db.service.norca", dns.TypeA))
		must.Len(t, 1, got)
		must.StrHasPrefix(t, "cname:billing", got[0])
	}
	must.Eq(t, []string{"10.0.0.9"}, answers(s.query(t, "mixed.service.norca", dns.TypeA)))

	// a new target is answered once the cache has it
	s.catalog.set("eu", alias("a1", "billing-db", "billing-v2.example.com"))
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			got := answers(s.query(t, "billing-db.service.norca", dns.TypeA))
			return len(got) == 1 && got[0] == "cname:billing-v2.example.com."
		}),
		wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond),
	))
}

func TestDNS_ServiceRecords(t *testing.T) {
	ci.Parallel(t)

	s := newTestServer(t, Config{Namespaces: []string{"default", "prod"}, TTL: 7 * time.Second},
		structs.Topology{Region: "eu", Datacenter: "dc1"})

	web1 := instance("w1", "default", "web", "10.0.0.1", 8080)
	web1.Tags = []string{"blue"}
	web2 := instance("w2", "default", "web", "10.0.0.2", 8081)
	web6 := instance("w6", "default", "web", "fd00::6", 8082)
	sick := instance("w3", "default", "web", "10.0.0.3", 8083)
	sick.Health = structs.ServiceHealthCritical
	db := instance("d1", "prod", "db", "10.1.0.1", 5432)
	ext := instance("e1", "default", "ext", "db.example.com", 5432)
	s.catalog.set("eu", web1, web2, web6, sick, db, ext)
	s.catalog.set("us", instance("u1", "prod", "db", "10.9.0.1", 5432))

	// A and AAAA of the healthy instances, with the configured TTL
	resp := s.query(t, "web.service.norca", dns.TypeA)
	must.Eq(t, dns.RcodeSuccess, resp.Rcode)
	must.True(t, resp.Authoritative)
	must.Eq(t, []string{"10.0.0.1", "10.0.0.2"}, answers(resp))
	must.Eq(t, uint32(7), resp.Answer[0].Header().Ttl)

	resp = s.query(t, "WEB.service.norca.", dns.TypeAAAA)
	must.Eq(t, []string{"fd00::6"}, answers(resp))

	// SRV records point to addr names, resolved in the additional section
	resp = s.query(t, "web.service.norca", dns.TypeSRV)
	must.Eq(t, []string{"0a000001.addr.norca.:8080", "0a000002.addr.norca.:8081",
		"fd000000000000000000000000000006.addr.norca.:8082"}, answers(resp))
	must.Len(t, 3, resp.Extra)

	resp = s.query(t, "0a000001.addr.norca", dns.TypeA)
	must.Eq(t, []string{"10.0.0.1"}, answers(resp))

	// tags, in both name styles
	must.Eq(t, []string{"10.0.0.1"}, answers(s.query(t, "blue.web.service.norca", dns.TypeA)))
	must.Eq(t, []string{"0a000001.addr.norca.:8080"}, answers(s.query(t, "_web._blue.service.norca", dns.TypeSRV)))
	must.Len(t, 3, s.query(t, "_web._tcp.service.norca", dns.TypeSRV).Answer)

	// namespaces and regions: a name may carry the own region; a name of
	// another region is refused and never leaves the region
	must.Eq(t, dns.RcodeNameError, s.query(t, "db.service.norca", dns.TypeA).Rcode)
	must.Eq(t, []string{"10.1.0.1"}, answers(s.query(t, "db.service.prod.norca", dns.TypeA)))
	must.Eq(t, []string{"10.1.0.1"}, answers(s.query(t, "db.service.prod.eu.norca", dns.TypeA)))
	must.Eq(t, []string{"10.1.0.1"}, answers(s.query(t, "db.service.prod.EU.norca", dns.TypeA)))
	resp = s.query(t, "db.service.prod.us.norca", dns.TypeA)
	must.Eq(t, dns.RcodeRefused, resp.Rcode)
	must.Len(t, 0, resp.Answer)
	must.Eq(t, dns.RcodeRefused, s.query(t, "db.service.secret.norca", dns.TypeA).Rcode)

	// host name addresses are CNAMEs
	must.Eq(t, []string{"cname:db.example.com."}, answers(s.query(t, "ext.service.norca", dns.TypeA)))
	must.Eq(t, []string{"cname:db.example.com."}, answers(s.query(t, "ext.service.norca", dns.TypeCNAME)))
	must.Len(t, 0, s.query(t, "web.service.norca", dns.TypeCNAME).Answer)

	// unknown services and names
	resp = s.query(t, "nope.service.norca", dns.TypeA)
	must.Eq(t, dns.RcodeNameError, resp.Rcode)
	must.Len(t, 1, resp.Ns)
	must.Eq(t, dns.RcodeNameError, s.query(t, "web.node.norca", dns.TypeA).Rcode)

	// the zone apex
	must.Len(t, 1, s.query(t, "norca", dns.TypeSOA).Answer)

	// Consul names are not answered without consul_compat, nor recursed
	must.Eq(t, dns.RcodeRefused, s.query(t, "web.service.consul", dns.TypeA).Rcode)

	// TCP works as well
	must.Eq(t, []string{"10.0.0.1", "10.0.0.2"}, answers(s.exchange(t, "tcp", "web.service.norca", dns.TypeA)))

	must.Eq(t, map[string]bool{"eu": true}, s.catalog.askedRegions())
}

func TestDNS_ConsulCompat(t *testing.T) {
	ci.Parallel(t)

	s := newTestServer(t, Config{ConsulCompat: true, ConsulDatacenterIsRegion: true, Domain: "cluster"},
		structs.Topology{Region: "eu", Datacenter: "dc1"})
	s.catalog.set("eu", instance("w1", "default", "web", "10.0.0.1", 8080))
	s.catalog.set("us", instance("u1", "default", "web", "10.9.0.1", 8080))

	must.Eq(t, []string{"10.0.0.1"}, answers(s.query(t, "web.service.consul", dns.TypeA)))
	must.Eq(t, []string{"10.0.0.1"}, answers(s.query(t, "web.service.cluster", dns.TypeA)))
	must.Eq(t, []string{"0a000001.addr.consul.:8080"}, answers(s.query(t, "_web._tcp.service.consul", dns.TypeSRV)))

	// the datacenter is the region: the own one is answered, another one
	// is refused and never asked
	must.Eq(t, []string{"10.0.0.1"}, answers(s.query(t, "web.service.eu.consul", dns.TypeA)))
	must.Eq(t, []string{"10.0.0.1"}, answers(s.query(t, "web.service.eu.dc.consul", dns.TypeA)))
	must.Eq(t, dns.RcodeRefused, s.query(t, "web.service.us.consul", dns.TypeA).Rcode)
	must.Eq(t, dns.RcodeRefused, s.query(t, "web.service.us.dc.consul", dns.TypeA).Rcode)
	must.Eq(t, dns.RcodeRefused, s.query(t, "_web._tcp.service.us.consul", dns.TypeSRV).Rcode)
	must.Eq(t, map[string]bool{"eu": true}, s.catalog.askedRegions())
}

// Without datacenter_is_region the datacenter label of a Consul name selects
// a datacenter of the own region.
func TestDNS_ConsulDatacenter(t *testing.T) {
	ci.Parallel(t)

	s := newTestServer(t, Config{ConsulCompat: true}, structs.Topology{Region: "eu", Datacenter: "dc1"})
	other := instance("w2", "default", "web", "10.0.0.2", 8080)
	other.Datacenter = "dc2"
	s.catalog.set("eu", instance("w1", "default", "web", "10.0.0.1", 8080), other)

	must.Eq(t, []string{"10.0.0.2"}, answers(s.query(t, "web.service.dc2.consul", dns.TypeA)))
	must.Eq(t, dns.RcodeNameError, s.query(t, "web.service.us.consul", dns.TypeA).Rcode)
	must.Eq(t, map[string]bool{"eu": true}, s.catalog.askedRegions())
}

func TestDNS_Truncation(t *testing.T) {
	ci.Parallel(t)

	s := newTestServer(t, Config{}, structs.Topology{Region: "eu", Datacenter: "dc1"})
	var regs []*structs.ServiceRegistration
	for i := 0; i < 100; i++ {
		regs = append(regs, instance(fmt.Sprintf("w%d", i), "default", "web", fmt.Sprintf("10.0.%d.%d", i/250, i%250+1), 8080))
	}
	s.catalog.set("eu", regs...)

	resp := s.query(t, "web.service.norca", dns.TypeSRV)
	must.True(t, resp.Truncated)
	must.Less(t, 100, len(resp.Answer))

	resp = s.exchange(t, "tcp", "web.service.norca", dns.TypeSRV)
	must.False(t, resp.Truncated)
	must.Len(t, 100, resp.Answer)
}

func TestDNS_Recursion(t *testing.T) {
	ci.Parallel(t)

	// an upstream nameserver
	upstream := &dns.Server{Addr: "127.0.0.1:0", Net: "udp"}
	upstream.Handler = dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(req)
		m.Answer = append(m.Answer, &dns.A{
			Hdr: dns.RR_Header{Name: req.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
			A:   net.ParseIP("192.0.2.1"),
		})
		_ = w.WriteMsg(m)
	})
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	must.NoError(t, err)
	upstream.PacketConn = pc
	go func() { _ = upstream.ActivateAndServe() }()
	t.Cleanup(func() { _ = upstream.Shutdown() })

	s := newTestServer(t, Config{Recursors: []string{pc.LocalAddr().String()}},
		structs.Topology{Region: "eu", Datacenter: "dc1"})

	resp := s.query(t, "example.com", dns.TypeA)
	must.Eq(t, dns.RcodeSuccess, resp.Rcode)
	must.Eq(t, []string{"192.0.2.1"}, answers(resp))

	// a dead recursor fails the query
	dead := newTestServer(t, Config{Recursors: []string{"127.0.0.1:1"}}, structs.Topology{Region: "eu"})
	must.Eq(t, dns.RcodeServerFailure, dead.query(t, "example.com", dns.TypeA).Rcode)
}

// TestDNS_TopologyAcceptance is the acceptance scenario of the plan: with
// prefer = "datacenter" and min_local = 2, a client in a datacenter gets the
// instances of its datacenter while at least two are healthy there, the rest
// of its region when only one is left, and no answer when the region has
// none: another region is never used.
func TestDNS_TopologyAcceptance(t *testing.T) {
	ci.Parallel(t)

	s := newTestServer(t, Config{}, structs.Topology{Region: "eu", Datacenter: "fsn1"})
	settings := &structs.ServiceDiscovery{Prefer: "datacenter", MinLocal: 2, OverflowFraction: pointer.Of(0.2)}

	inst := func(id, dc, ip string, healthy bool) *structs.ServiceRegistration {
		r := instance(id, "default", "api", ip, 80)
		r.Datacenter = dc
		r.Discovery = settings
		if !healthy {
			r.Health = structs.ServiceHealthCritical
		}
		return r
	}

	s.catalog.set("eu",
		inst("a", "fsn1", "10.0.0.1", true), inst("b", "fsn1", "10.0.0.2", true),
		inst("c", "nbg1", "10.0.1.1", true), inst("d", "nbg1", "10.0.1.2", true))
	s.catalog.set("us", inst("u", "ash", "10.9.0.1", true))

	lookup := func() []string { return answers(s.query(t, "api.service.norca", dns.TypeA)) }
	eventually := func(exp []string) {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(
			wait.BoolFunc(func() bool { return fmt.Sprint(lookup()) == fmt.Sprint(exp) }),
			wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond),
		), must.Sprint(exp))
	}

	eventually([]string{"10.0.0.1", "10.0.0.2"})

	s.catalog.set("eu",
		inst("a", "fsn1", "10.0.0.1", true), inst("b", "fsn1", "10.0.0.2", false),
		inst("c", "nbg1", "10.0.1.1", true), inst("d", "nbg1", "10.0.1.2", true))
	eventually([]string{"10.0.0.1", "10.0.1.1", "10.0.1.2"})

	s.catalog.set("eu",
		inst("a", "fsn1", "10.0.0.1", false), inst("b", "fsn1", "10.0.0.2", false),
		inst("c", "nbg1", "10.0.1.1", false), inst("d", "nbg1", "10.0.1.2", false))
	eventually([]string{})
	must.Eq(t, dns.RcodeNameError, s.query(t, "api.service.norca", dns.TypeA).Rcode)

	// back to health
	s.catalog.set("eu", inst("a", "fsn1", "10.0.0.1", true), inst("b", "fsn1", "10.0.0.2", true))
	eventually([]string{"10.0.0.1", "10.0.0.2"})

}

// Lookups of names that do not exist are answered until one client asked for
// too many of them. That client still finds the services that are in use, and
// the others are not affected.
func TestDNS_ManyUnknownNames(t *testing.T) {
	ci.Parallel(t)

	s := newTestServer(t, Config{}, structs.Topology{Region: "eu", Datacenter: "dc1"})
	s.catalog.set("eu",
		instance("i1", "default", "api", "10.0.0.1", 80),
		instance("i2", "default", "web", "10.0.0.2", 80))
	must.Eq(t, []string{"10.0.0.1"}, answers(s.query(t, "api.service.norca", dns.TypeA)))

	queryFrom := func(ip, name string) *dns.Msg {
		m := new(dns.Msg)
		m.SetQuestion(dns.Fqdn(name), dns.TypeA)
		c := &dns.Client{Timeout: 5 * time.Second, Dialer: &net.Dialer{LocalAddr: &net.UDPAddr{IP: net.ParseIP(ip)}}}
		resp, _, err := c.Exchange(m, s.Addr())
		must.NoError(t, err)
		return resp
	}

	refused := -1
	for i := range 5000 {
		rcode := queryFrom("127.0.0.1", fmt.Sprintf("n%d.service.norca", i)).Rcode
		if rcode != dns.RcodeNameError {
			must.Eq(t, dns.RcodeServerFailure, rcode)
			refused = i
			break
		}
	}
	must.Greater(t, 500, refused)

	must.Eq(t, []string{"10.0.0.1"}, answers(queryFrom("127.0.0.1", "api.service.norca")))
	must.Eq(t, []string{"10.0.0.2"}, answers(queryFrom("127.0.0.2", "web.service.norca")))
}

// Names in the DNS have no case: that of a service, its namespace, a tag and a
// datacenter make no difference.
func TestDNS_CaseOfNames(t *testing.T) {
	ci.Parallel(t)

	s := newTestServer(t, Config{ConsulCompat: true, Namespaces: []string{"Default", "Prod", "Team-*"}},
		structs.Topology{Region: "eu", Datacenter: "dc1"})
	first, second := instance("i1", "default", "Web", "10.0.0.1", 80), instance("i2", "default", "web", "10.0.0.2", 80)
	first.Tags, first.Datacenter = []string{"Blue"}, "DC1"
	second.Tags = []string{"green"}
	s.catalog.set("eu", first, second,
		instance("i3", "Prod", "API", "10.0.0.3", 80),
		instance("i4", "team-A", "api", "10.0.0.4", 80),
		instance("i5", "other", "api", "10.0.0.5", 80))

	for name, want := range map[string][]string{
		"web.service.norca":             {"10.0.0.1", "10.0.0.2"},
		"WEB.Service.Norca":             {"10.0.0.1", "10.0.0.2"},
		"web.service.DEFAULT.norca":     {"10.0.0.1", "10.0.0.2"},
		"blue.web.service.norca":        {"10.0.0.1"},
		"_Web._GREEN.service.norca":     {"10.0.0.2"},
		"web.service.dc1.consul":        {"10.0.0.1", "10.0.0.2"},
		"api.service.prod.norca":        {"10.0.0.3"},
		"Api.service.pRod.ns.consul":    {"10.0.0.3"},
		"api.service.team-a.norca":      {"10.0.0.4"},
		"api.service.TEAM-A.EU.norca":   {"10.0.0.4"},
		"red.web.service.default.norca": nil,
		"other.service.default.norca":   nil,
	} {
		must.Eq(t, want, answers(s.query(t, name, dns.TypeA)), must.Sprint(name))
	}
	must.Eq(t, dns.RcodeRefused, s.query(t, "api.service.other.norca", dns.TypeA).Rcode)
}

// A service with more instances than fit into a message is answered with a
// random part of them.
func TestDNS_ManyInstances(t *testing.T) {
	ci.Parallel(t)

	s := newTestServer(t, Config{}, structs.Topology{Region: "eu", Datacenter: "dc1"})
	name := "a-name-that-takes-some-room-in-each-of-the-records-of-the-answer"
	var regs []*structs.ServiceRegistration
	for i := range 5000 {
		regs = append(regs, instance(fmt.Sprint(i), "default", name[:63], fmt.Sprintf("10.0.%d.%d", i/250, i%250), 20000+i%1000))
	}
	s.catalog.set("eu", regs...)

	question := name[:63] + ".service.norca"
	for _, qtype := range []uint16{dns.TypeA, dns.TypeSRV} {
		must.True(t, s.exchange(t, "udp", question, qtype).Truncated)

		first := s.exchange(t, "tcp", question, qtype)
		must.False(t, first.Truncated)
		must.Greater(t, 500, len(first.Answer))
		must.LessEq(t, maxAnswers, len(first.Answer))
		must.NotEq(t, answers(first), answers(s.exchange(t, "tcp", question, qtype)))
	}
}

// A server that has only just started stops too.
func TestServer_ShutdownAtOnce(t *testing.T) {
	ci.Parallel(t)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			s, err := New(testlog.HCLogger(t), Config{Bind: "127.0.0.1:0", Domain: "norca"}, nil)
			if err != nil {
				t.Error(err)
				return
			}
			s.Shutdown()
		}
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the server does not stop")
	}
}
