// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	rigger "github.com/bacanoo-io/norca/rigger"
)

// servedOverHTTP serves the repository g over the smart HTTP protocol of
// git (upload-pack only) and returns its URL: a server keeps a mirror of a
// repository fetched over the network, never of a local one, which it
// reads in place.
func servedOverHTTP(t *testing.T, g *gitRepo) string {
	t.Helper()

	ep, err := transport.NewEndpoint("http://test.invalid/repo")
	must.NoError(t, err)

	srv := server.NewServer(server.MapLoader{ep.String(): g.r.Storer})

	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, err := srv.NewUploadPackSession(ep, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer s.Close() //nolint:errcheck // a test server

		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info/refs"):
			refs, err := s.AdvertisedReferencesContext(r.Context())
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}

			refs.Prefix = [][]byte{[]byte("# service=git-upload-pack"), pktline.Flush}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_ = refs.Encode(w)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-upload-pack"):
			req := packp.NewUploadPackRequest()
			if err := req.Decode(r.Body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}

			resp, err := s.UploadPack(r.Context(), req)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			defer resp.Close() //nolint:errcheck // a test server

			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			_ = resp.Encode(w)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(h.Close)

	return h.URL + "/repo"
}

// forgetCache empties the cache of the registries of the server of p: it
// is then a server that did not run their syncs, as a leader elected after
// them is, while the state holds the commit of each last sync.
func (p *riggerPackageTest) forgetCache() {
	p.t.Helper()

	r, err := p.r.s.riggerRegistriesOf()
	must.NoError(p.t, err)

	cache := filepath.Dir(r.noGlobal)
	entries, err := os.ReadDir(cache)
	must.NoError(p.t, err)

	for _, e := range entries {
		must.NoError(p.t, os.RemoveAll(filepath.Join(cache, e.Name())))
	}
}

// A server that did not run the sync of a registry (a leader elected after
// it) reads the registry at the commit the servers recorded for that sync,
// fetching it: a package with a source of the global registry is checked
// by its index, and a source of a git registry without trusted keys by the
// copy of the registry, as on the server that synced.
func TestRiggerPackage_SyncedOnAnotherServer(t *testing.T) {
	ci.Parallel(t)

	t.Run("the index of the global registry", func(t *testing.T) {
		ci.Parallel(t)

		p := newRiggerPackageTestUnsynced(t)
		must.NoError(t, p.r.apply(structs.RiggerGlobalRegistry, map[string]any{"type": "global", "source": servedOverHTTP(t, p.idx)}))
		_, err := p.r.sync(structs.RiggerGlobalRegistry)
		must.NoError(t, err)

		archive := p.pack(redisStack, nil)
		p.planReady(RiggerStackRequest{Files: archive})

		p.forgetCache()

		plan, err := p.plan(RiggerStackRequest{Files: archive})
		must.NoError(t, err)
		must.NoError(t, plan.Plan.CheckRefused())
	})

	t.Run("the copy of a git registry", func(t *testing.T) {
		ci.Parallel(t)

		p := newRiggerPackageTest(t)
		served := servedOverHTTP(t, p.modules)
		archive := p.pack(webOfAcme(served), nil)

		p.planReady(RiggerStackRequest{Files: p.pack(redisStack, nil)})
		must.NoError(t, p.r.apply("mods", map[string]any{"type": "git", "source": served}))
		_, err := p.r.sync("mods")
		must.NoError(t, err)
		p.upsertAdmission("registries", `release.sources.all(s, s.kind == "`+rigger.SourceRegistry+`")`,
			"only sources of registries are allowed")

		p.forgetCache()

		plan, err := p.plan(RiggerStackRequest{Files: archive})
		must.NoError(t, err)
		must.NoError(t, plan.Plan.CheckRefused())
	})
}
