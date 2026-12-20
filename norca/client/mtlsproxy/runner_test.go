// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package mtlsproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// fakeServers answers the RPCs of the runner from memory, with blocking
// queries.
type fakeServers struct {
	lock       sync.Mutex
	index      uint64
	intentions []*structs.ServiceIntention
	regs       map[string][]*structs.ServiceRegistration // region/namespace/name
	discovery  map[string]*structs.ServiceDiscovery      // region/namespace/name
	calls      map[string]int
	tokens     map[string]string // method -> last token
	regions    map[string]bool   // regions of the catalog reads
}

func newFakeServers() *fakeServers {
	return &fakeServers{index: 1, regs: make(map[string][]*structs.ServiceRegistration),
		discovery: make(map[string]*structs.ServiceDiscovery),
		calls:     make(map[string]int), tokens: make(map[string]string), regions: make(map[string]bool)}
}

func (f *fakeServers) update(fn func()) {
	f.lock.Lock()
	defer f.lock.Unlock()
	fn()
	f.index++
}

func (f *fakeServers) wait(q *structs.QueryOptions) {
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		f.lock.Lock()
		index := f.index
		f.lock.Unlock()
		if q.MinQueryIndex == 0 || index > q.MinQueryIndex {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (f *fakeServers) RPC(method string, args, reply any) error {
	switch method {
	case "ServiceIntention.List":
		a := args.(*structs.ServiceIntentionListRequest)
		f.wait(&a.QueryOptions)
		f.lock.Lock()
		defer f.lock.Unlock()
		f.calls[method]++
		f.tokens[method] = a.AuthToken
		r := reply.(*structs.ServiceIntentionListResponse)
		for _, i := range f.intentions {
			if i.Namespace == a.Namespace {
				r.Intentions = append(r.Intentions, i)
			}
		}
		r.Index = f.index
	case structs.ServiceRegistrationGetServiceRPCMethod:
		a := args.(*structs.ServiceRegistrationByNameRequest)
		f.wait(&a.QueryOptions)
		f.lock.Lock()
		defer f.lock.Unlock()
		f.calls[method]++
		f.tokens[method] = a.AuthToken
		f.regions[a.Region] = true
		r := reply.(*structs.ServiceRegistrationByNameResponse)
		r.Services = f.regs[a.Region+"/"+a.Namespace+"/"+a.ServiceName]
		r.Discovery = f.discovery[a.Region+"/"+a.Namespace+"/"+a.ServiceName]
		r.Index = f.index
	default:
		return fmt.Errorf("unexpected RPC %s", method)
	}
	return nil
}

func instance(address string, port int, mode string) *structs.ServiceRegistration {
	return &structs.ServiceRegistration{Address: address, Port: port, Ready: true,
		Meta: map[string]string{structs.MTLSServiceMetaKey: mode}}
}

// writeIdentity writes the files of the mtls hook, with a trust bundle of
// a new CA, and returns a line of the PEM of that CA.
func writeIdentity(t *testing.T, dir, cert string) string {
	t.Helper()
	ca, _, _ := testCA(t, "global.norca")
	must.NoError(t, os.MkdirAll(dir, 0o755))
	must.NoError(t, os.WriteFile(filepath.Join(dir, certFile), []byte(cert), 0o600))
	must.NoError(t, os.WriteFile(filepath.Join(dir, keyFile), []byte("key"), 0o600))
	must.NoError(t, os.WriteFile(filepath.Join(dir, bundleFile), ca, 0o600))
	return strings.Split(string(ca), "\n")[1]
}

func waitForFile(t *testing.T, dir, name, substr string) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			b, err := os.ReadFile(filepath.Join(dir, name))
			return err == nil && strings.Contains(string(b), substr)
		}),
		wait.Timeout(5*time.Second),
		wait.Gap(10*time.Millisecond),
	), must.Sprintf("%s does not contain %q", name, substr))
}

func TestRunner_Sidecar(t *testing.T) {
	ci.Parallel(t)

	servers := newFakeServers()
	servers.intentions = []*structs.ServiceIntention{
		{Namespace: "default", SourceNamespace: "default", Source: "web", Destination: "api", Action: "allow"},
	}
	servers.regs["global/default/postgres"] = []*structs.ServiceRegistration{
		instance("10.0.0.1", 24000, structs.MTLSModeSidecar),
		instance("10.0.0.9", 5432, ""), // not an mtls instance
	}
	servers.regs["global/cache/redis"] = []*structs.ServiceRegistration{
		instance("10.0.0.5", 6379, structs.MTLSModeApp),
	}
	servers.regs["eu/cache/redis"] = []*structs.ServiceRegistration{
		instance("192.168.1.1", 6379, structs.MTLSModeApp),
	}

	tmp := t.TempDir()
	certDir := filepath.Join(tmp, "mtls")
	confDir := filepath.Join(tmp, "envoy")
	must.NoError(t, os.MkdirAll(confDir, 0o755))
	ca1 := writeIdentity(t, certDir, "CERT-1")

	r := NewRunner(RunnerConfig{
		Logger:       hclog.NewNullLogger(),
		RPC:          servers.RPC,
		CatalogToken: func() string { return "catalog-token" },
		NodeSecret:   func() string { return "node-secret" },
		Region:       "global",
		CertDir:      certDir,
		Writer:       &Writer{Dir: confDir},
		Interval:     20 * time.Millisecond,
		Sidecar: &Sidecar{
			NodeID: "n", Cluster: "api", ConfigDir: "/secrets/envoy",
			Namespace: "default", Service: "api", Region: "global",
			InboundPort: 25000, AppAddress: "127.0.0.1", AppPort: 8080,
			Upstreams: []Upstream{
				{Name: "db", LocalPort: 5432, Namespace: "default", Service: "postgres"},
				{Name: "cache", LocalPort: 6379, Namespace: "cache", Service: "redis"},
			},
		},
	})
	must.NoError(t, r.Start(context.Background()))
	defer r.Stop()

	// the first configuration is complete when Start returns
	for _, name := range []string{BootstrapFile, ListenersFile, ClustersFile, CertSecretFile, TrustSecretFile,
		"eds-upstream_db.json", "eds-upstream_cache.json"} {
		_, err := os.Stat(filepath.Join(confDir, name))
		must.NoError(t, err, must.Sprintf("missing %s", name))
	}
	waitForFile(t, confDir, ListenersFile, "web.service.default.norca")
	waitForFile(t, confDir, "eds-upstream_db.json", "10.0.0.1")
	waitForFile(t, confDir, "eds-upstream_cache.json", "10.0.0.5")
	waitForFile(t, confDir, ClustersFile, "redis.service.cache.global.norca")

	// the upstreams are services of the region: they trust the CAs of the
	// trust bundle of the region
	waitForFile(t, confDir, "sds-trust-upstream_db.json", ca1)
	waitForFile(t, confDir, "sds-trust-upstream_cache.json", ca1)
	cache, err := os.ReadFile(filepath.Join(confDir, "eds-upstream_cache.json"))
	must.NoError(t, err)
	must.StrNotContains(t, string(cache), "192.168.1.1")
	db, err := os.ReadFile(filepath.Join(confDir, "eds-upstream_db.json"))
	must.NoError(t, err)
	must.StrNotContains(t, string(db), "10.0.0.9")

	// intentions, instances and certificates are followed
	servers.update(func() {
		servers.intentions = append(servers.intentions, &structs.ServiceIntention{
			Namespace: "default", SourceNamespace: "default", Source: "batch", Destination: "api", Action: "allow"})
		servers.regs["global/default/postgres"] = append(servers.regs["global/default/postgres"],
			instance("10.0.0.2", 24001, structs.MTLSModeApp))
	})
	waitForFile(t, confDir, ListenersFile, "batch.service.default.norca")
	waitForFile(t, confDir, "eds-upstream_db.json", "10.0.0.2")

	// a new trust bundle (a CA rotation of the region) is followed
	ca2 := writeIdentity(t, certDir, "CERT-2")
	waitForFile(t, confDir, CertSecretFile, "CERT-2")
	waitForFile(t, confDir, "sds-trust-upstream_db.json", ca2)

	servers.lock.Lock()
	must.Eq(t, "node-secret", servers.tokens["ServiceIntention.List"])
	must.Eq(t, "catalog-token", servers.tokens[structs.ServiceRegistrationGetServiceRPCMethod])
	must.Eq(t, map[string]bool{"global": true}, servers.regions)
	servers.lock.Unlock()
}

func TestRunner_SidecarWithoutCertificate(t *testing.T) {
	ci.Parallel(t)

	tmp := t.TempDir()
	r := NewRunner(RunnerConfig{
		Logger:       hclog.NewNullLogger(),
		RPC:          newFakeServers().RPC,
		CatalogToken: func() string { return "" },
		NodeSecret:   func() string { return "" },
		Region:       "global",
		CertDir:      filepath.Join(tmp, "missing"),
		Writer:       &Writer{Dir: tmp},
		Sidecar:      &Sidecar{Namespace: "default", Service: "api", Region: "global"},
	})
	must.ErrorContains(t, r.Start(context.Background()), "workload certificate")
}

// listenerNames returns the names of the listeners of lds.json.
func listenerNames(t *testing.T, dir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, ListenersFile))
	if err != nil {
		return nil
	}
	var lds struct {
		Resources []struct {
			Name string `json:"name"`
		} `json:"resources"`
	}
	must.NoError(t, json.Unmarshal(b, &lds))
	names := make([]string, 0, len(lds.Resources))
	for _, l := range lds.Resources {
		names = append(names, l.Name)
	}
	return names
}

// TestRunner_SetUpstreams checks that a new upstream list of a running
// sidecar (an in-place job update) is rendered at once: the listener of an
// added upstream appears, the one of a removed upstream goes away.
func TestRunner_SetUpstreams(t *testing.T) {
	ci.Parallel(t)

	servers := newFakeServers()
	servers.regs["global/default/a"] = []*structs.ServiceRegistration{instance("10.0.0.1", 24000, structs.MTLSModeSidecar)}
	servers.regs["global/default/b"] = []*structs.ServiceRegistration{instance("10.0.0.2", 24001, structs.MTLSModeApp)}

	tmp := t.TempDir()
	certDir := filepath.Join(tmp, "mtls")
	confDir := filepath.Join(tmp, "envoy")
	must.NoError(t, os.MkdirAll(confDir, 0o755))
	writeIdentity(t, certDir, "CERT-1")

	upstreamA := Upstream{Name: "a", LocalPort: 7001, Namespace: "default", Service: "a"}
	upstreamB := Upstream{Name: "b", LocalPort: 7002, Namespace: "default", Service: "b"}
	r := NewRunner(RunnerConfig{
		Logger:       hclog.NewNullLogger(),
		RPC:          servers.RPC,
		CatalogToken: func() string { return "" },
		NodeSecret:   func() string { return "" },
		Region:       "global",
		CertDir:      certDir,
		Writer:       &Writer{Dir: confDir},
		// only a new upstream list renders again within the test
		Interval: time.Hour,
		Sidecar: &Sidecar{
			NodeID: "n", Cluster: "api", ConfigDir: "/secrets/envoy",
			Namespace: "default", Service: "api", Region: "global",
			InboundPort: 25000, AppAddress: "127.0.0.1", AppPort: 8080,
			Upstreams: []Upstream{upstreamA},
		},
	})
	must.NoError(t, r.Start(context.Background()))
	defer r.Stop()
	must.Eq(t, []string{"inbound", "upstream_a"}, listenerNames(t, confDir))

	waitForListeners := func(want []string) {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(
			wait.BoolFunc(func() bool { return slices.Equal(want, listenerNames(t, confDir)) }),
			wait.Timeout(5*time.Second),
			wait.Gap(10*time.Millisecond),
		), must.Func(func() string { return fmt.Sprintf("listeners %v, want %v", listenerNames(t, confDir), want) }))
	}

	upstreams := []Upstream{upstreamA, upstreamB}
	r.SetUpstreams(upstreams)
	// the runner keeps its own copy of the list
	upstreams[1].LocalPort = 1
	waitForListeners([]string{"inbound", "upstream_a", "upstream_b"})
	waitForFile(t, confDir, "eds-upstream_b.json", "10.0.0.2")
	waitForFile(t, confDir, ListenersFile, `"port_value": 7002`)

	r.SetUpstreams([]Upstream{upstreamB})
	waitForListeners([]string{"inbound", "upstream_b"})
	// The writer removes the endpoints of a removed cluster after it wrote
	// the listeners, so the removal is waited for too.
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			_, err := os.Stat(filepath.Join(confDir, "eds-upstream_a.json"))
			return os.IsNotExist(err)
		}),
		wait.Timeout(5*time.Second),
		wait.Gap(10*time.Millisecond),
	), must.Sprint("the endpoints of the removed upstream are left"))
	lds, err := os.ReadFile(filepath.Join(confDir, ListenersFile))
	must.NoError(t, err)
	must.StrNotContains(t, string(lds), `"port_value": 7001`)
	cds, err := os.ReadFile(filepath.Join(confDir, ClustersFile))
	must.NoError(t, err)
	must.StrNotContains(t, string(cds), "upstream_a")
}

// TestRunner_Topology checks that the endpoints of an upstream follow the
// topology preference of its service: with prefer = "datacenter" the
// instances of the client's datacenter, and the rest of the region once none
// is left there.
func TestRunner_Topology(t *testing.T) {
	ci.Parallel(t)

	inDC := func(dc string, r *structs.ServiceRegistration) *structs.ServiceRegistration {
		r.Datacenter = dc
		return r
	}
	noFraction := 0.0
	servers := newFakeServers()
	servers.regs["eu/default/db"] = []*structs.ServiceRegistration{
		inDC("dc-a", instance("10.0.0.1", 24000, structs.MTLSModeSidecar)),
		inDC("dc-b", instance("10.0.1.1", 24000, structs.MTLSModeSidecar)),
	}
	servers.discovery["eu/default/db"] = &structs.ServiceDiscovery{
		Prefer: structs.DiscoveryPreferDatacenter, OverflowFraction: &noFraction}

	tmp := t.TempDir()
	certDir := filepath.Join(tmp, "mtls")
	confDir := filepath.Join(tmp, "envoy")
	must.NoError(t, os.MkdirAll(confDir, 0o755))
	writeIdentity(t, certDir, "CERT-1")

	r := NewRunner(RunnerConfig{
		Logger:       hclog.NewNullLogger(),
		RPC:          servers.RPC,
		CatalogToken: func() string { return "" },
		NodeSecret:   func() string { return "" },
		Region:       "eu",
		Datacenter:   "dc-a",
		CertDir:      certDir,
		Writer:       &Writer{Dir: confDir},
		Interval:     20 * time.Millisecond,
		Sidecar: &Sidecar{
			NodeID: "n", Cluster: "api", ConfigDir: "/secrets/envoy",
			Namespace: "default", Service: "api", Region: "eu",
			InboundPort: 25000, AppAddress: "127.0.0.1", AppPort: 8080,
			Upstreams: []Upstream{{Name: "db", LocalPort: 5432, Namespace: "default", Service: "db"}},
		},
	})
	must.NoError(t, r.Start(context.Background()))
	defer r.Stop()

	eds := func() string {
		b, err := os.ReadFile(filepath.Join(confDir, "eds-upstream_db.json"))
		must.NoError(t, err)
		return string(b)
	}
	waitForFile(t, confDir, "eds-upstream_db.json", "10.0.0.1")
	must.StrNotContains(t, eds(), "10.0.1.1")

	// the instance of the datacenter goes away: the other datacenter serves
	servers.update(func() {
		servers.regs["eu/default/db"] = servers.regs["eu/default/db"][1:]
	})
	waitForFile(t, confDir, "eds-upstream_db.json", "10.0.1.1")
	must.StrNotContains(t, eds(), "10.0.0.1")
}

func TestWriter(t *testing.T) {
	ci.Parallel(t)

	dir := t.TempDir()
	w := &Writer{Dir: dir, PruneEndpoints: true}
	changed, err := w.Write(map[string][]byte{ListenersFile: []byte("l1"), "eds-a.json": []byte("a")})
	must.NoError(t, err)
	must.True(t, changed)

	changed, err = w.Write(map[string][]byte{ListenersFile: []byte("l1"), "eds-a.json": []byte("a")})
	must.NoError(t, err)
	must.False(t, changed)

	// a new writer (client restart) compares with the files on disk
	w = &Writer{Dir: dir, PruneEndpoints: true}
	changed, err = w.Write(map[string][]byte{ListenersFile: []byte("l1"), "eds-a.json": []byte("a")})
	must.NoError(t, err)
	must.False(t, changed)

	must.NoError(t, os.WriteFile(filepath.Join(dir, "unrelated"), []byte("x"), 0o600))
	changed, err = w.Write(map[string][]byte{ListenersFile: []byte("l2")})
	must.NoError(t, err)
	must.True(t, changed)
	b, err := os.ReadFile(filepath.Join(dir, ListenersFile))
	must.NoError(t, err)
	must.Eq(t, "l2", string(b))
	_, err = os.Stat(filepath.Join(dir, "eds-a.json"))
	must.True(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(dir, "unrelated"))
	must.NoError(t, err)

	// no temporary files are left behind
	entries, err := os.ReadDir(dir)
	must.NoError(t, err)
	must.Len(t, 2, entries)

	// without PruneEndpoints, the files a write doesn't include stay
	keep := t.TempDir()
	must.NoError(t, os.WriteFile(filepath.Join(keep, "eds-a.json"), []byte("a"), 0o600))
	changed, err = (&Writer{Dir: keep}).Write(map[string][]byte{RBACFileName: []byte("r")})
	must.NoError(t, err)
	must.True(t, changed)
	_, err = os.Stat(filepath.Join(keep, "eds-a.json"))
	must.NoError(t, err)
}
