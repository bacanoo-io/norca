// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package mtlsproxy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// rbacFileJSON is the part of an RBAC file the tests look at.
type rbacFileJSON struct {
	VersionInfo string `json:"version_info"`
	Resources   []struct {
		Type        string `json:"@type"`
		Name        string `json:"name"`
		TypedConfig struct {
			Type       string `json:"@type"`
			StatPrefix string `json:"stat_prefix"`
			Rules      struct {
				Action   string             `json:"action"`
				Policies map[string]*Policy `json:"policies"`
			} `json:"rules"`
		} `json:"typed_config"`
	} `json:"resources"`
}

// parseRBACFile decodes an RBAC file and checks its envelope: one
// TypedExtensionConfig named RBACResourceName holding an ALLOW network RBAC
// filter. It returns the policies.
func parseRBACFile(t *testing.T, b []byte) map[string]*Policy {
	t.Helper()
	var f rbacFileJSON
	must.NoError(t, json.Unmarshal(b, &f))
	must.NotEq(t, "", f.VersionInfo)
	must.Len(t, 1, f.Resources)
	r := f.Resources[0]
	must.Eq(t, typeExtensionConfig, r.Type)
	must.Eq(t, RBACResourceName, r.Name)
	must.Eq(t, typeRBAC, r.TypedConfig.Type)
	must.NotEq(t, "", r.TypedConfig.StatPrefix)
	must.Eq(t, "ALLOW", r.TypedConfig.Rules.Action)
	must.NotNil(t, r.TypedConfig.Rules.Policies)
	return r.TypedConfig.Rules.Policies
}

// policySNIs returns the requested server names the permissions of a policy
// match, failing on any other kind of permission.
func policySNIs(t *testing.T, p *Policy) []*StringMatcher {
	t.Helper()
	var out []*StringMatcher
	for _, perm := range p.Permissions {
		must.MapLen(t, 1, perm)
		raw, ok := perm["requested_server_name"]
		must.True(t, ok, must.Sprintf("unexpected permission %v", perm))
		b, err := json.Marshal(raw)
		must.NoError(t, err)
		var m StringMatcher
		must.NoError(t, json.Unmarshal(b, &m))
		out = append(out, &m)
	}
	return out
}

// rbacAllowed evaluates the ALLOW filter like Envoy for a connection with the
// SNI name sni from peer: a policy matches when one of its permissions and
// one of its principals match.
func rbacAllowed(t *testing.T, policies map[string]*Policy, sni string, peer peer) bool {
	t.Helper()
	for _, p := range policies {
		permitted := false
		for _, m := range policySNIs(t, p) {
			if matchString(t, m, sni) {
				permitted = true
			}
		}
		if !permitted {
			continue
		}
		for _, principal := range p.Principals {
			if matchPrincipal(t, principal, peer) {
				return true
			}
		}
	}
	return false
}

func rbacService(service string) RBACService {
	return RBACService{Namespace: "default", Service: service, SNI: ServiceName(service, "default", "global")}
}

func TestRBACFile_Golden(t *testing.T) {
	ci.Parallel(t)

	in := func(srcNS, src, dst, action string) *structs.ServiceIntention {
		return &structs.ServiceIntention{Namespace: "default", SourceNamespace: srcNS, Source: src, Destination: dst, Action: action}
	}
	api, db := rbacService("api"), rbacService("db")
	web, batch, admin := newPeer("default", "global", "web"), newPeer("default", "global", "batch"), newPeer("default", "global", "admin")
	prod := newPeer("prod", "global", "web")

	type check struct {
		sni     string
		peer    peer
		allowed bool
	}
	cases := []struct {
		name       string
		services   []RBACService
		intentions []*structs.ServiceIntention
		checks     []check
	}{
		{
			name:       "allow",
			services:   []RBACService{api},
			intentions: []*structs.ServiceIntention{in("default", "web", "api", "allow")},
			checks: []check{
				{sni: api.SNI, peer: web, allowed: true},
				{sni: api.SNI, peer: batch},
				{sni: api.SNI, peer: prod},
			},
		},
		{
			name:     "precedence",
			services: []RBACService{api},
			intentions: []*structs.ServiceIntention{
				in("*", "*", "*", "deny"),
				in("default", "*", "api", "allow"),
				in("default", "batch", "api", "deny"),
				in("default", "web", "db", "allow"),
			},
			checks: []check{
				{sni: api.SNI, peer: web, allowed: true},
				// the more specific deny wins over the allow of the namespace
				{sni: api.SNI, peer: batch},
				// the wildcard deny decides for other namespaces
				{sni: api.SNI, peer: prod},
			},
		},
		{
			name:       "wildcard",
			services:   []RBACService{api},
			intentions: []*structs.ServiceIntention{in("*", "*", "api", "allow")},
			checks: []check{
				{sni: api.SNI, peer: web, allowed: true},
				{sni: api.SNI, peer: prod, allowed: true},
				{sni: db.SNI, peer: web},
			},
		},
		{
			name:     "two-services",
			services: []RBACService{db, api},
			intentions: []*structs.ServiceIntention{
				in("default", "web", "api", "allow"),
				in("default", "batch", "db", "allow"),
				in("default", "admin", "*", "allow"),
			},
			checks: []check{
				{sni: api.SNI, peer: web, allowed: true},
				{sni: db.SNI, peer: web},
				{sni: db.SNI, peer: batch, allowed: true},
				{sni: api.SNI, peer: batch},
				{sni: api.SNI, peer: admin, allowed: true},
				{sni: db.SNI, peer: admin, allowed: true},
			},
		},
	}

	files := make(map[string][]byte)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, err := RBACFile(tc.services, tc.intentions, true)
			must.NoError(t, err)
			files[tc.name+".json"] = b

			policies := parseRBACFile(t, b)
			must.MapNotEmpty(t, policies)
			for _, c := range tc.checks {
				must.Eq(t, c.allowed, rbacAllowed(t, policies, c.sni, c.peer),
					must.Sprintf("sni %s, peer %v", c.sni, c.peer))
			}

			// the output is deterministic, whatever the order of the
			// services and intentions
			services := slices.Clone(tc.services)
			slices.Reverse(services)
			intentions := slices.Clone(tc.intentions)
			slices.Reverse(intentions)
			again, err := RBACFile(services, intentions, true)
			must.NoError(t, err)
			must.Eq(t, string(b), string(again))
		})
	}
	checkGolden(t, "rbac", files)

	// separate policies per service, named after it
	b, err := RBACFile([]RBACService{api, db}, cases[3].intentions, true)
	must.NoError(t, err)
	for name, p := range parseRBACFile(t, b) {
		snis := policySNIs(t, p)
		must.Len(t, 1, snis)
		switch snis[0].Exact {
		case api.SNI:
			must.StrHasPrefix(t, "default/api ", name)
		case db.SNI:
			must.StrHasPrefix(t, "default/db ", name)
		default:
			t.Fatalf("policy %q for unexpected SNI %q", name, snis[0].Exact)
		}
		must.True(t, snis[0].IgnoreCase)
	}
}

// TestRBACFile_UnknownSNIHasNoPolicy checks that the policies only permit
// the SNI names of the given services: a connection for any other name
// matches no policy and is refused.
func TestRBACFile_UnknownSNIHasNoPolicy(t *testing.T) {
	ci.Parallel(t)

	api := rbacService("api")
	intentions := []*structs.ServiceIntention{
		{Namespace: "default", SourceNamespace: "*", Source: "*", Destination: "*", Action: "allow"},
	}
	b, err := RBACFile([]RBACService{api}, intentions, true)
	must.NoError(t, err)
	policies := parseRBACFile(t, b)
	must.MapNotEmpty(t, policies)
	for _, p := range policies {
		for _, m := range policySNIs(t, p) {
			must.Eq(t, api.SNI, m.Exact)
		}
	}

	web := newPeer("default", "global", "web")
	must.True(t, rbacAllowed(t, policies, api.SNI, web))
	must.True(t, rbacAllowed(t, policies, "API.service.default.global.norca", web))
	must.False(t, rbacAllowed(t, policies, ServiceName("db", "default", "global"), web))
	must.False(t, rbacAllowed(t, policies, "", web))

	// without services nothing is allowed
	b, err = RBACFile(nil, intentions, true)
	must.NoError(t, err)
	must.MapEmpty(t, parseRBACFile(t, b))
}

// TestRBACFile_BeforeFirstFetchDeniesAll checks the file written before the
// intentions were read: a valid filter without policies, which allows
// nothing.
func TestRBACFile_BeforeFirstFetchDeniesAll(t *testing.T) {
	ci.Parallel(t)

	intentions := []*structs.ServiceIntention{
		{Namespace: "default", SourceNamespace: "default", Source: "web", Destination: "api", Action: "allow"},
	}
	b, err := RBACFile([]RBACService{rbacService("api")}, intentions, false)
	must.NoError(t, err)
	policies := parseRBACFile(t, b)
	must.MapEmpty(t, policies)
	must.False(t, rbacAllowed(t, policies, rbacService("api").SNI, newPeer("default", "global", "web")))
}

func TestRBACFile_InvalidService(t *testing.T) {
	ci.Parallel(t)

	_, err := RBACFile([]RBACService{{Namespace: "default", Service: "api"}}, nil, true)
	must.ErrorContains(t, err, "SNI")
	_, err = RBACFile([]RBACService{{Namespace: "default", SNI: "api.service.default.global.norca"}}, nil, true)
	must.ErrorContains(t, err, "service")
}

func readRBACPolicies(t *testing.T, dir string) map[string]*Policy {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, RBACFileName))
	must.NoError(t, err)
	return parseRBACFile(t, b)
}

// TestRBACWriter checks the writer of the RBAC file: written when Start
// returns, and again when the intentions or the services change.
func TestRBACWriter(t *testing.T) {
	ci.Parallel(t)

	servers := newFakeServers()
	servers.intentions = []*structs.ServiceIntention{
		{Namespace: "default", SourceNamespace: "default", Source: "web", Destination: "api", Action: "allow"},
		{Namespace: "other", SourceNamespace: "other", Source: "batch", Destination: "api", Action: "allow"},
	}
	dir := t.TempDir()
	api, db := rbacService("api"), rbacService("db")
	services := []RBACService{api}
	w := NewRBACWriter(RBACWriterConfig{
		Logger:     hclog.NewNullLogger(),
		RPC:        servers.RPC,
		NodeSecret: func() string { return "node-secret" },
		Region:     "global",
		Namespace:  "default",
		Writer:     &Writer{Dir: dir},
		Services:   services,
	})
	// the writer keeps its own copy of the services
	services[0] = db
	must.NoError(t, w.Start(context.Background()))
	defer w.Stop()

	web, batch := newPeer("default", "global", "web"), newPeer("default", "global", "batch")
	policies := readRBACPolicies(t, dir)
	must.True(t, rbacAllowed(t, policies, api.SNI, web))
	must.False(t, rbacAllowed(t, policies, api.SNI, batch))
	must.False(t, rbacAllowed(t, policies, db.SNI, web))

	// an intention change is written
	servers.update(func() {
		servers.intentions = append(servers.intentions, &structs.ServiceIntention{
			Namespace: "default", SourceNamespace: "default", Source: "batch", Destination: "*", Action: "allow"})
	})
	waitForFile(t, dir, RBACFileName, "batch.service.default.norca")
	must.True(t, rbacAllowed(t, readRBACPolicies(t, dir), api.SNI, batch))

	// and a change of the services
	w.SetServices([]RBACService{api, db})
	waitForFile(t, dir, RBACFileName, db.SNI)
	policies = readRBACPolicies(t, dir)
	must.True(t, rbacAllowed(t, policies, db.SNI, batch))
	must.False(t, rbacAllowed(t, policies, db.SNI, web))

	servers.lock.Lock()
	must.Eq(t, "node-secret", servers.tokens["ServiceIntention.List"])
	servers.lock.Unlock()

	// the temporary files of the atomic replacement are gone
	entries, err := os.ReadDir(dir)
	must.NoError(t, err)
	must.Len(t, 1, entries)
	must.Eq(t, RBACFileName, entries[0].Name())
}

// TestRBACWriter_LeavesOtherFiles checks that the RBAC writer only writes its
// file: the mtls directory also holds the files of the job's own Envoy, whose
// names may look like the EDS and SDS files of a sidecar.
func TestRBACWriter_LeavesOtherFiles(t *testing.T) {
	ci.Parallel(t)

	servers := newFakeServers()
	dir := t.TempDir()
	others := map[string]string{"eds-x.json": "eds", "sds-trust-x.json": "sds", "cert.pem": "cert"}
	for name, content := range others {
		must.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	w := NewRBACWriter(RBACWriterConfig{
		Logger:     hclog.NewNullLogger(),
		RPC:        servers.RPC,
		NodeSecret: func() string { return "" },
		Region:     "global",
		Namespace:  "default",
		Writer:     &Writer{Dir: dir},
		Services:   []RBACService{rbacService("api")},
	})
	must.NoError(t, w.Start(context.Background()))
	defer w.Stop()

	// a rewrite after an intention change leaves them too
	servers.update(func() {
		servers.intentions = append(servers.intentions, &structs.ServiceIntention{
			Namespace: "default", SourceNamespace: "default", Source: "web", Destination: "api", Action: "allow"})
	})
	waitForFile(t, dir, RBACFileName, "web.service.default.norca")

	for name, content := range others {
		b, err := os.ReadFile(filepath.Join(dir, name))
		must.NoError(t, err, must.Sprintf("%s was removed", name))
		must.Eq(t, content, string(b))
	}
}

// TestRBACWriter_DeniesAllBeforeFirstFetch checks that a writer whose servers
// don't answer in time writes a file that allows nothing, and the intentions
// once they arrive.
func TestRBACWriter_DeniesAllBeforeFirstFetch(t *testing.T) {
	ci.Parallel(t)

	servers := newFakeServers()
	servers.intentions = []*structs.ServiceIntention{
		{Namespace: "default", SourceNamespace: "default", Source: "web", Destination: "api", Action: "allow"},
	}
	release := make(chan struct{})
	rpc := func(method string, args, reply any) error {
		select {
		case <-release:
			return servers.RPC(method, args, reply)
		default:
			return errors.New("no cluster leader")
		}
	}
	dir := t.TempDir()
	w := NewRBACWriter(RBACWriterConfig{
		Logger:     hclog.NewNullLogger(),
		RPC:        rpc,
		NodeSecret: func() string { return "" },
		Region:     "global",
		Namespace:  "default",
		Writer:     &Writer{Dir: dir},
		Services:   []RBACService{rbacService("api")},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	must.NoError(t, w.Start(ctx))
	defer w.Stop()
	must.MapEmpty(t, readRBACPolicies(t, dir))

	close(release)
	waitForFile(t, dir, RBACFileName, "web.service.default.norca")
}
