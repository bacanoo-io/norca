// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/fedpackage"
	"github.com/bacanoo-io/norca/rigger/sign"
)

// fedEndpointRegion is the region of the servers of the endpoint tests, the
// origin of their federation.
const fedEndpointRegion = "global"

// fedStackHCL is the stack.hcl of a configuration package: the stack
// federation of the namespace norca-system, the one a federation run applies,
// with the release ns of the local module that makes the namespace team, and
// the module blocks of extra.
func fedStackHCL(extra string) string {
	return "rigger {\n  name      = \"federation\"\n  namespace = \"norca-system\"\n}\n\n" +
		"module \"ns\" {\n  source = \"./modules/ns\"\n}\n" + extra
}

// fedPackageFiles is the stack of a configuration package at the root: the
// release ns, whose namespace has the description desc, and the module web
// of one job, which only the module blocks of extra use.
func fedPackageFiles(desc, extra string) fstest.MapFS {
	return fstest.MapFS{
		"stack.hcl":                     {Data: []byte(fedStackHCL(extra))},
		"modules/ns/metadata.hcl":       {Data: []byte("module {\n  name    = \"ns\"\n  version = \"1.0.0\"\n}\n")},
		"modules/ns/team.namespace.hcl": {Data: fmt.Appendf(nil, "namespace \"team\" {\n  description = %q\n}\n", desc)},
		"modules/web/metadata.hcl":      {Data: []byte("module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n")},
		"modules/web/web.norca.hcl": {Data: []byte(`job "web" {
  datacenters = ["dc1"]

  group "web" {
    task "web" {
      driver = "mock_driver"
    }
  }
}
`)},
	}
}

// fedTestKey is a signing key of the tests with the PEM of its public key and
// its ID.
type fedTestKey struct {
	key *ecdsa.PrivateKey
	pem string
	id  string
}

func newFedTestKey(t *testing.T) fedTestKey {
	t.Helper()
	key, err := sign.GenerateKey()
	must.NoError(t, err)
	pub, err := sign.MarshalPublicKey(&key.PublicKey)
	must.NoError(t, err)
	id, err := sign.KeyID(&key.PublicKey)
	must.NoError(t, err)
	return fedTestKey{key: key, pem: string(pub), id: id}
}

// fedServerLineage is the lineage of the config of the federation in the
// region of s, which must hold one: the lineage a package published there is
// signed for.
func fedServerLineage(t *testing.T, s *Server) string {
	t.Helper()
	return federationLineageOf(t, federationJS(t, s))
}

// fedTestPackage packs the stack in the directory dir of files into an
// envelope, signed with keys for the pair signed and the lineage (module
// federation, version "<epoch>.<version>"), and returns it with the digest
// of the stack. An empty lineage signs a statement that names none.
func fedTestPackage(t *testing.T, lineage string, files fstest.MapFS, dir string, signed structs.FederationPair, keys ...fedTestKey) ([]byte, string) {
	t.Helper()
	eng, err := rigger.New(riggerEvaluationOptions()...)
	must.NoError(t, err)
	// Read without fetching: a package with a remote module is packed too.
	st, diags := eng.ReadStack(t.Context(), files, dir)
	must.False(t, diags.HasErrors(), must.Sprint(diags))
	archive, err := st.Archive()
	must.NoError(t, err)
	digest, err := st.Digest()
	must.NoError(t, err)
	sigs := make([]sign.Signature, 0, len(keys))
	for _, k := range keys {
		version := fmt.Sprintf("%d.%d", signed.Epoch, signed.Version)
		sig, err := sign.Sign(k.key, digest, "federation", version)
		if lineage != "" {
			sig, err = sign.ForLineage(k.key, digest, "federation", version, lineage)
		}
		must.NoError(t, err)
		sigs = append(sigs, sig)
	}
	envelope, err := fedpackage.Write(archive, sigs)
	must.NoError(t, err)
	return envelope, digest
}

// fedPublishRequest is the publish of the envelope for pair with the digest,
// the public keys of keys and the token, in region.
func fedPublishRequest(region, token string, envelope []byte, digest string, pair structs.FederationPair, keys ...fedTestKey) *structs.FederationPublishRequest {
	req := &structs.FederationPublishRequest{
		Package: envelope,
		Epoch:   pair.Epoch,
		Version: pair.Version,
		Digest:  digest,
		Message: fmt.Sprintf("publish %d.%d", pair.Epoch, pair.Version),
		WriteRequest: structs.WriteRequest{
			Region:    region,
			AuthToken: token,
		},
	}
	for _, k := range keys {
		req.PublicKeys = append(req.PublicKeys, k.pem)
	}
	return req
}

// fedPublish calls Federation.Publish.
func fedPublish(s *Server, req *structs.FederationPublishRequest) (*structs.FederationPublishResponse, error) {
	var resp structs.FederationPublishResponse
	err := s.RPC("Federation.Publish", req, &resp)
	return &resp, err
}

// fedQuery is the query options of a read in region with the token.
func fedQuery(region, token string) structs.QueryOptions {
	return structs.QueryOptions{Region: region, AuthToken: token}
}

// fedCurrent calls Federation.Current.
func fedCurrent(s *Server, region, token string) (*structs.FederationCurrentResponse, error) {
	var resp structs.FederationCurrentResponse
	err := s.RPC("Federation.Current", &structs.FederationCurrentRequest{QueryOptions: fedQuery(region, token)}, &resp)
	return &resp, err
}

// fedHistory calls Federation.History.
func fedHistory(s *Server, region, token string) (*structs.FederationHistoryResponse, error) {
	var resp structs.FederationHistoryResponse
	err := s.RPC("Federation.History", &structs.FederationHistoryRequest{QueryOptions: fedQuery(region, token)}, &resp)
	return &resp, err
}

// fedPackage calls Federation.Package.
func fedPackage(s *Server, region, token, name string) (*structs.FederationPackageResponse, error) {
	var resp structs.FederationPackageResponse
	err := s.RPC("Federation.Package", &structs.FederationPackageRequest{Name: name, QueryOptions: fedQuery(region, token)}, &resp)
	return &resp, err
}

// fedOriginCheck calls Federation.OriginCheck.
func fedOriginCheck(s *Server, region, token string) (*structs.FederationOriginCheckResponse, error) {
	var resp structs.FederationOriginCheckResponse
	err := s.RPC("Federation.OriginCheck", &structs.FederationOriginCheckRequest{QueryOptions: fedQuery(region, token)}, &resp)
	return &resp, err
}

// startFederationEndpointServer starts an ACL server of the region
// fedEndpointRegion, the origin of a federation of regions, and waits until
// its leader made the sources of the packages and the config. It returns the
// server and its management token.
func startFederationEndpointServer(t *testing.T, regions []string, opts ...func(*Config)) (*Server, *structs.ACLToken) {
	t.Helper()
	enable := enableFederation(t, &config.FederationConfig{Origin: fedEndpointRegion, Regions: regions})
	s, root, cleanup := TestACLServer(t, func(c *Config) {
		enable(c)
		c.Region = fedEndpointRegion
		c.AuthoritativeRegion = fedEndpointRegion
		for _, opt := range opts {
			opt(c)
		}
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	waitFederationSources(t, federationJS(t, s))
	return s, root
}

// waitFederationSources waits until the packages and the config are sources
// in the account FEDERATION that js sees.
func waitFederationSources(t *testing.T, js jetstream.JetStream) {
	t.Helper()
	waitFederation(t, func() error {
		for _, name := range []string{bus.FederationPackagesStream, bus.FederationConfigStream} {
			stream, err := js.Stream(t.Context(), name)
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			if stream.CachedInfo().Config.Mirror != nil {
				return fmt.Errorf("%s is a mirror", name)
			}
		}
		return nil
	})
}

// createPackagesSource makes OBJ_fed-packages by hand as a source of the
// origin us.
func createPackagesSource(t *testing.T, js jetstream.JetStream) {
	t.Helper()
	cfg := federationSpecNamed(t, "us", []string{"us"}, bus.FederationPackagesStream).SourceConfig(1)
	waitBus(t, func() (bool, error) {
		_, err := js.CreateStream(t.Context(), cfg)
		return err == nil, err
	})
}

// mustNoFederationWrite fails unless the packages hold no object and the
// config no key but its lineage, which a config gets when it is made.
func mustNoFederationWrite(t *testing.T, js jetstream.JetStream) {
	t.Helper()
	store, err := js.ObjectStore(t.Context(), bus.FederationPackagesBucket)
	must.NoError(t, err)
	_, err = store.List(t.Context())
	must.ErrorIs(t, err, jetstream.ErrNoObjectsFound)
	kv, err := js.KeyValue(t.Context(), bus.FederationConfigBucket)
	must.NoError(t, err)
	keys, err := kv.Keys(t.Context())
	if !errors.Is(err, jetstream.ErrNoKeysFound) {
		must.NoError(t, err)
		must.Eq(t, []string{structs.FederationLineageKey}, keys)
	}
}

// The first publish takes the pair (1, 1): Current shows its pointer, History
// one item signed by the key of the publish, and Package the envelope as it
// was sent. The next publish takes (1, 2); a pair that skips a version is
// refused.
func TestFederationPublish_FirstAndNext(t *testing.T) {
	ci.Parallel(t)

	s, root := startFederationEndpointServer(t, []string{fedEndpointRegion})
	key := newFedTestKey(t)

	first := structs.FederationPair{Epoch: 1, Version: 1}
	envelope, digest := fedTestPackage(t, fedServerLineage(t, s), fedPackageFiles("v1", ""), ".", first, key)
	resp, err := fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, envelope, digest, first, key))
	must.NoError(t, err)
	object := structs.FederationObjectName(1, 1, digest)
	want := structs.FederationPointer{Epoch: 1, Version: 1, Digest: digest, Object: object}
	must.Eq(t, want, resp.Pointer)
	must.SliceEmpty(t, resp.Warnings)

	current, err := fedCurrent(s, fedEndpointRegion, root.SecretID)
	must.NoError(t, err)
	must.NotNil(t, current.Pointer)
	must.Eq(t, want, *current.Pointer)
	must.Eq(t, structs.FederationPair{Epoch: 1, Version: 2}, current.Next)
	must.Eq(t, fedEndpointRegion, current.Region)
	must.Eq(t, fedEndpointRegion, current.Origin)
	must.Eq(t, []string{fedEndpointRegion}, current.Regions)
	must.False(t, current.Mirror)
	must.SliceEmpty(t, current.Warnings)

	history, err := fedHistory(s, fedEndpointRegion, root.SecretID)
	must.NoError(t, err)
	must.Len(t, 1, history.Items)
	must.Eq(t, first, history.Items[0].Pair)
	must.Eq(t, key.id, history.Items[0].Signer)
	must.Eq(t, "publish 1.1", history.Items[0].Message)
	must.False(t, history.Items[0].Time.IsZero())

	pkg, err := fedPackage(s, fedEndpointRegion, root.SecretID, object)
	must.NoError(t, err)
	must.True(t, bytes.Equal(envelope, pkg.Package))

	second := structs.FederationPair{Epoch: 1, Version: 2}
	envelope2, digest2 := fedTestPackage(t, fedServerLineage(t, s), fedPackageFiles("v2", ""), ".", second, key)
	_, err = fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, envelope2, digest2, second, key))
	must.NoError(t, err)

	skipped := structs.FederationPair{Epoch: 1, Version: 4}
	envelope4, digest4 := fedTestPackage(t, fedServerLineage(t, s), fedPackageFiles("v4", ""), ".", skipped, key)
	_, err = fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, envelope4, digest4, skipped, key))
	must.ErrorContains(t, err, "next pair")

	history, err = fedHistory(s, fedEndpointRegion, root.SecretID)
	must.NoError(t, err)
	must.Len(t, 2, history.Items)
	must.Eq(t, second, history.Items[0].Pair)
	must.Eq(t, first, history.Items[1].Pair)

	current, err = fedCurrent(s, fedEndpointRegion, root.SecretID)
	must.NoError(t, err)
	must.Eq(t, second.Version, current.Pointer.Version)
	must.Eq(t, structs.FederationPair{Epoch: 1, Version: 3}, current.Next)
}

// Two publishers of the pair (1, 1), with different keys: exactly one wins.
// The object holds the envelope of the winner and the history its signer
// only; the loser is told that its pair is not the next one.
func TestFederationPublish_Race(t *testing.T) {
	ci.Parallel(t)

	s, root := startFederationEndpointServer(t, []string{fedEndpointRegion})
	pair := structs.FederationPair{Epoch: 1, Version: 1}
	files := fedPackageFiles("raced", "")

	keys := []fedTestKey{newFedTestKey(t), newFedTestKey(t)}
	envelopes := make([][]byte, len(keys))
	var digest string
	for i, k := range keys {
		envelopes[i], digest = fedTestPackage(t, fedServerLineage(t, s), files, ".", pair, k)
	}

	errs := make([]error, len(keys))
	var wg sync.WaitGroup
	for i, k := range keys {
		wg.Go(func() {
			_, errs[i] = fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, envelopes[i], digest, pair, k))
		})
	}
	wg.Wait()

	winner := -1
	for i, err := range errs {
		if err == nil {
			must.Eq(t, -1, winner, must.Sprint("both publishes succeeded"))
			winner = i
			continue
		}
		must.ErrorContains(t, err, "next pair")
	}
	must.NotEq(t, -1, winner, must.Sprintf("no publish succeeded: %v", errs))

	pkg, err := fedPackage(s, fedEndpointRegion, root.SecretID, structs.FederationObjectName(1, 1, digest))
	must.NoError(t, err)
	must.True(t, bytes.Equal(envelopes[winner], pkg.Package), must.Sprint("the object is not the winner's envelope"))

	history, err := fedHistory(s, fedEndpointRegion, root.SecretID)
	must.NoError(t, err)
	must.Len(t, 1, history.Items)
	must.Eq(t, keys[winner].id, history.Items[0].Signer)
}

// Every publish that breaks a rule is refused and writes nothing.
func TestFederationPublish_Refusals(t *testing.T) {
	ci.Parallel(t)

	// The region us is in the list but never runs: a publish evaluates
	// its region file locally.
	s, root := startFederationEndpointServer(t, []string{fedEndpointRegion, "us"})
	js := federationJS(t, s)
	key, other := newFedTestKey(t), newFedTestKey(t)
	pair := structs.FederationPair{Epoch: 1, Version: 1}
	reader := mock.CreatePolicyAndToken(t, s.State(), 1001, "fed-read", `federation { policy = "read" }`)

	// signed returns the publish of the stack of files at the root, signed
	// for pair by key.
	signed := func(files fstest.MapFS) *structs.FederationPublishRequest {
		envelope, digest := fedTestPackage(t, fedServerLineage(t, s), files, ".", pair, key)
		return fedPublishRequest(fedEndpointRegion, root.SecretID, envelope, digest, pair, key)
	}
	plain := fedPackageFiles("refused", "")

	withRegionFile := fedPackageFiles("refused", "\nmodule \"worker\" {\n  source  = \"./modules/web\"\n  enabled = var.enable_worker\n}\n")
	withRegionFile["variables.hcl"] = &fstest.MapFile{Data: []byte("variable \"enable_worker\" {\n  default = false\n}\n")}
	withRegionFile["regions/us.vars.hcl"] = &fstest.MapFile{Data: []byte("enable_worker = true\n")}

	// Each region is checked with its own rigger.region, as its run
	// evaluates it.
	byRegion := fedPackageFiles("refused", "\nmodule \"worker\" {\n  source  = \"./modules/web\"\n  enabled = rigger.region == \"us\"\n}\n")

	// A package is of every region: its stack names none.
	namedRegion := fedPackageFiles("refused", "")
	namedRegion["stack.hcl"] = &fstest.MapFile{Data: []byte(strings.Replace(fedStackHCL(""), "}\n\nmodule", "  region    = \"us\"\n}\n\nmodule", 1))}

	// Each region's federation run applies only the stack federation of
	// the namespace norca-system; a stack that names no namespace is of
	// default.
	withStack := func(from, to string) fstest.MapFS {
		files := fedPackageFiles("refused", "")
		files["stack.hcl"] = &fstest.MapFile{Data: []byte(strings.Replace(fedStackHCL(""), from, to, 1))}
		return files
	}
	otherName := withStack(`name      = "federation"`, `name      = "fed"`)
	otherNamespace := withStack(`namespace = "norca-system"`, `namespace = "default"`)
	noNamespace := withStack("  namespace = \"norca-system\"\n", "")

	notAtRoot := fstest.MapFS{}
	for name, f := range plain {
		notAtRoot["s/"+name] = f
	}

	cases := []struct {
		name string
		req  func() *structs.FederationPublishRequest
		want string
	}{
		{
			name: "a job",
			req: func() *structs.FederationPublishRequest {
				return signed(fedPackageFiles("refused", "\nmodule \"web\" {\n  source = \"./modules/web\"\n}\n"))
			},
			want: "Kind not allowed in a configuration package",
		},
		{
			name: "a job in one region",
			req:  func() *structs.FederationPublishRequest { return signed(withRegionFile) },
			want: "region us",
		},
		{
			name: "a job in the region us by rigger.region",
			req:  func() *structs.FederationPublishRequest { return signed(byRegion) },
			want: "region us: ",
		},
		{
			name: "a region named",
			req:  func() *structs.FederationPublishRequest { return signed(namedRegion) },
			want: "a federation stack names no region",
		},
		{
			name: "another stack name",
			req:  func() *structs.FederationPublishRequest { return signed(otherName) },
			want: `the stack of the package is "fed" in the namespace "norca-system": a federation stack is "federation" in the namespace "norca-system"`,
		},
		{
			name: "another namespace",
			req:  func() *structs.FederationPublishRequest { return signed(otherNamespace) },
			want: `the stack of the package is "federation" in the namespace "default": a federation stack is "federation" in the namespace "norca-system"`,
		},
		{
			name: "no namespace",
			req:  func() *structs.FederationPublishRequest { return signed(noNamespace) },
			want: `the stack of the package is "federation" in the namespace "default": a federation stack is "federation" in the namespace "norca-system"`,
		},
		{
			name: "a remote source",
			req: func() *structs.FederationPublishRequest {
				return signed(fedPackageFiles("refused", "\nmodule \"pg\" {\n  source  = \"example/postgres\"\n  version = \"1.0.0\"\n}\n"))
			},
			want: "example/postgres",
		},
		{
			name: "a stack not at the root",
			req: func() *structs.FederationPublishRequest {
				envelope, digest := fedTestPackage(t, fedServerLineage(t, s), notAtRoot, "s", pair, key)
				return fedPublishRequest(fedEndpointRegion, root.SecretID, envelope, digest, pair, key)
			},
			want: "root",
		},
		{
			name: "a signature of another pair",
			req: func() *structs.FederationPublishRequest {
				envelope, digest := fedTestPackage(t, fedServerLineage(t, s), plain, ".", structs.FederationPair{Epoch: 1, Version: 2}, key)
				return fedPublishRequest(fedEndpointRegion, root.SecretID, envelope, digest, pair, key)
			},
			want: "no signature",
		},
		{
			name: "no signature",
			req: func() *structs.FederationPublishRequest {
				envelope, digest := fedTestPackage(t, fedServerLineage(t, s), plain, ".", pair)
				return fedPublishRequest(fedEndpointRegion, root.SecretID, envelope, digest, pair, key)
			},
			want: "no signature",
		},
		{
			name: "a signature of a key not named",
			req: func() *structs.FederationPublishRequest {
				envelope, digest := fedTestPackage(t, fedServerLineage(t, s), plain, ".", pair, other)
				return fedPublishRequest(fedEndpointRegion, root.SecretID, envelope, digest, pair, key)
			},
			want: "no signature",
		},
		{
			name: "a digest mismatch",
			req: func() *structs.FederationPublishRequest {
				req := signed(plain)
				req.Digest = "sha256:" + strings.Repeat("0", 64)
				return req
			},
			want: "digest",
		},
		{
			name: "8 MiB and one byte",
			req: func() *structs.FederationPublishRequest {
				req := signed(plain)
				req.Package = make([]byte, fedpackage.MaxBytes+1)
				return req
			},
			want: "bytes",
		},
		{
			name: "a token that may only read",
			req: func() *structs.FederationPublishRequest {
				req := signed(plain)
				req.AuthToken = reader.SecretID
				return req
			},
			want: structs.ErrPermissionDenied.Error(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := fedPublish(s, tc.req())
			must.ErrorContains(t, err, tc.want)
			mustNoFederationWrite(t, js)
		})
	}

	// A package over the size is refused before the publish mutex: it does
	// not wait for another publish.
	t.Run("over the size while another publish runs", func(t *testing.T) {
		s.federationPublish.Lock()
		defer s.federationPublish.Unlock()
		req := signed(plain)
		req.Package = make([]byte, fedpackage.MaxBytes+1)
		done := make(chan error, 1)
		go func() {
			_, err := fedPublish(s, req)
			done <- err
		}()
		select {
		case err := <-done:
			must.ErrorContains(t, err, "more than")
		case <-time.After(10 * time.Second):
			t.Fatal("the publish waited for the publish mutex")
		}
	})

	// The region file refuses the package in us only: the own region,
	// without a file, passes.
	_, err := fedPublish(s, signed(withRegionFile))
	must.Error(t, err)
	must.StrNotContains(t, err.Error(), "region "+fedEndpointRegion+":")

	// A region that is not the origin refuses a publish before it reads
	// anything.
	t.Run("a region that is not the origin", func(t *testing.T) {
		enable := enableFederation(t, &config.FederationConfig{Origin: "us", Regions: []string{fedEndpointRegion, "us"}})
		spoke, spokeRoot, cleanup := TestACLServer(t, func(c *Config) {
			enable(c)
			c.Region = fedEndpointRegion
			c.AuthoritativeRegion = fedEndpointRegion
			c.federationLoopsOff = true
		})
		t.Cleanup(cleanup)
		testutil.WaitForLeader(t, spoke.RPC)

		req := signed(plain)
		req.AuthToken = spokeRoot.SecretID
		_, err := fedPublish(spoke, req)
		must.ErrorContains(t, err, "region global is not the origin us")
		must.SliceEmpty(t, streamNames(t, federationJS(t, spoke)))
	})
}

// A package signed for the config of another lineage is refused, whatever
// its pair: after 1.1 and 1.2 the config of the origin is made fresh, with a
// lineage of its own, and its next pair is 1.1 again. The envelopes signed
// for the old config, sent again in their order by a holder of publish who
// has no signing key, are refused, and so is a statement that names no
// lineage; nothing is written. The same stack signed for the new lineage is
// published, and Current and OriginCheck name that lineage.
func TestFederationPublish_OtherLineage(t *testing.T) {
	ci.Parallel(t)

	s, root := startFederationEndpointServer(t, []string{fedEndpointRegion})
	js := federationJS(t, s)
	ctx := t.Context()
	key := newFedTestKey(t)
	old := fedServerLineage(t, s)

	type sent struct {
		pair     structs.FederationPair
		envelope []byte
		digest   string
	}
	var replay []sent
	for v := uint64(1); v <= 2; v++ {
		pair := structs.FederationPair{Epoch: 1, Version: v}
		envelope, digest := fedTestPackage(t, old, fedPackageFiles(fmt.Sprintf("v%d", v), ""), ".", pair, key)
		_, err := fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, envelope, digest, pair, key))
		must.NoError(t, err)
		replay = append(replay, sent{pair: pair, envelope: envelope, digest: digest})
	}

	// The config and the packages are made fresh: the loop of the origin
	// makes its sources again, and the config gets a lineage of its own.
	for _, name := range []string{bus.FederationConfigStream, bus.FederationPackagesStream} {
		must.NoError(t, js.DeleteStream(ctx, name))
	}
	waitFederationSources(t, js)
	var fresh string
	waitFederation(t, func() error {
		stream, err := js.Stream(ctx, bus.FederationConfigStream)
		if err != nil {
			return err
		}
		if fresh, err = federationLineage(ctx, stream); err != nil || fresh == "" {
			return fmt.Errorf("the fresh config holds no lineage yet: %v", err)
		}
		return nil
	})
	must.NotEq(t, old, fresh)
	current, err := fedCurrent(s, fedEndpointRegion, root.SecretID)
	must.NoError(t, err)
	must.Eq(t, structs.FederationPair{Epoch: 1, Version: 1}, current.Next)
	must.Eq(t, fresh, current.Lineage)
	check, err := fedOriginCheck(s, fedEndpointRegion, root.SecretID)
	must.NoError(t, err)
	must.Eq(t, fresh, check.Lineage)

	first := replay[0]
	_, err = fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, first.envelope, first.digest, first.pair, key))
	must.ErrorContains(t, err, "400,", must.Sprint("the envelope signed as 1.1 of the old config was published in the fresh one"))
	must.ErrorContains(t, err, "of the lineage "+fresh)
	must.ErrorContains(t, err, "they name the lineage "+old)

	files := fedPackageFiles("v1", "")
	plain, digest := fedTestPackage(t, "", files, ".", first.pair, key)
	_, err = fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, plain, digest, first.pair, key))
	must.ErrorContains(t, err, "400,")
	must.ErrorContains(t, err, "none of them names a lineage")
	mustNoFederationWrite(t, js)

	envelope, digest := fedTestPackage(t, fresh, files, ".", first.pair, key)
	must.Eq(t, first.digest, digest)
	_, err = fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, envelope, digest, first.pair, key))
	must.NoError(t, err)
}

// A region whose promotion recorded the epoch 3 and that holds no pointer
// publishes (3, 1) first.
func TestFederationPublish_AfterPromotion(t *testing.T) {
	ci.Parallel(t)

	s, js, _ := startPromotionServer(t, &config.FederationConfig{Origin: "us", Regions: []string{"us"}})
	createConfigSource(t, js, map[string]string{bus.MetaFederationEpoch: "3"})
	createPackagesSource(t, js)

	current, err := fedCurrent(s, "us", "")
	must.NoError(t, err)
	must.Nil(t, current.Pointer)
	must.SliceEmpty(t, current.Warnings)
	must.Eq(t, structs.FederationPair{Epoch: 3, Version: 1}, current.Next)

	key := newFedTestKey(t)
	files := fedPackageFiles("promoted", "")
	for _, pair := range []structs.FederationPair{{Epoch: 1, Version: 1}, {Epoch: 3, Version: 2}, {Epoch: 4, Version: 1}} {
		envelope, digest := fedTestPackage(t, fedServerLineage(t, s), files, ".", pair, key)
		_, err := fedPublish(s, fedPublishRequest("us", "", envelope, digest, pair, key))
		must.ErrorContains(t, err, "next pair", must.Sprintf("pair %v", pair))
	}
	mustNoFederationWrite(t, js)

	pair := structs.FederationPair{Epoch: 3, Version: 1}
	envelope, digest := fedTestPackage(t, fedServerLineage(t, s), files, ".", pair, key)
	resp, err := fedPublish(s, fedPublishRequest("us", "", envelope, digest, pair, key))
	must.NoError(t, err)
	must.Eq(t, structs.FederationPointer{Epoch: 3, Version: 1, Digest: digest, Object: structs.FederationObjectName(3, 1, digest)}, resp.Pointer)
}

// A value on current that is no pointer: Current returns no pointer and one
// warning, and the next pair comes from the recorded epoch; a publish of that
// pair replaces the value.
func TestFederationCurrent_InvalidPointer(t *testing.T) {
	ci.Parallel(t)

	s, js, _ := startPromotionServer(t, &config.FederationConfig{Origin: "us", Regions: []string{"us"}})
	createConfigSource(t, js, map[string]string{bus.MetaFederationEpoch: "2"})
	createPackagesSource(t, js)
	kv, err := js.KeyValue(t.Context(), bus.FederationConfigBucket)
	must.NoError(t, err)
	_, err = kv.Put(t.Context(), structs.FederationCurrentKey, []byte(`{"type":"io.nats.jetstream.api.v1.stream_info_response"}`))
	must.NoError(t, err)

	current, err := fedCurrent(s, "us", "")
	must.NoError(t, err)
	must.Nil(t, current.Pointer)
	must.Len(t, 1, current.Warnings)
	must.StrContains(t, current.Warnings[0], "pointer")
	must.Eq(t, structs.FederationPair{Epoch: 2, Version: 1}, current.Next)

	check, err := fedOriginCheck(s, "us", "")
	must.NoError(t, err)
	must.Nil(t, check.Pointer)

	pair := structs.FederationPair{Epoch: 2, Version: 1}
	key := newFedTestKey(t)
	envelope, digest := fedTestPackage(t, fedServerLineage(t, s), fedPackageFiles("repaired", ""), ".", pair, key)
	_, err = fedPublish(s, fedPublishRequest("us", "", envelope, digest, pair, key))
	must.NoError(t, err)

	current, err = fedCurrent(s, "us", "")
	must.NoError(t, err)
	must.NotNil(t, current.Pointer)
	must.Eq(t, uint64(2), current.Pointer.Epoch)
	must.SliceEmpty(t, current.Warnings)
}

// The next pair is never at or below the history: after 1.1 and 1.2, a value
// on current that is no pointer, and later a deleted key, leave the next pair
// after the highest history key, 1.3 and then 1.4, not 1.1; the publishes of
// those pairs pass, and the history keys written before stay as they were.
func TestFederationCurrent_NextAfterHistory(t *testing.T) {
	ci.Parallel(t)

	s, root := startFederationEndpointServer(t, []string{fedEndpointRegion})
	js := federationJS(t, s)
	kv, err := js.KeyValue(t.Context(), bus.FederationConfigBucket)
	must.NoError(t, err)
	key := newFedTestKey(t)
	publish := func(t *testing.T, pair structs.FederationPair) {
		t.Helper()
		envelope, digest := fedTestPackage(t, fedServerLineage(t, s), fedPackageFiles(fmt.Sprintf("v%d.%d", pair.Epoch, pair.Version), ""), ".", pair, key)
		_, err := fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, envelope, digest, pair, key))
		must.NoError(t, err, must.Sprintf("publishing %v", pair))
	}
	publish(t, structs.FederationPair{Epoch: 1, Version: 1})
	publish(t, structs.FederationPair{Epoch: 1, Version: 2})
	before, err := kv.Get(t.Context(), structs.FederationHistoryKey(1, 1))
	must.NoError(t, err)

	for _, tc := range []struct {
		name  string
		clear func(t *testing.T)
		next  structs.FederationPair
	}{
		{name: "a value that is no pointer", next: structs.FederationPair{Epoch: 1, Version: 3}, clear: func(t *testing.T) {
			_, err := kv.Put(t.Context(), structs.FederationCurrentKey, []byte(jetStreamAPIAnswer))
			must.NoError(t, err)
		}},
		{name: "a deleted key", next: structs.FederationPair{Epoch: 1, Version: 4}, clear: func(t *testing.T) {
			must.NoError(t, kv.Delete(t.Context(), structs.FederationCurrentKey))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.clear(t)
			current, err := fedCurrent(s, fedEndpointRegion, root.SecretID)
			must.NoError(t, err)
			must.Nil(t, current.Pointer)
			must.Eq(t, tc.next, current.Next)

			publish(t, tc.next)
			after, err := kv.Get(t.Context(), structs.FederationHistoryKey(1, 1))
			must.NoError(t, err)
			must.Eq(t, before.Revision(), after.Revision())
			must.True(t, bytes.Equal(before.Value(), after.Value()))
		})
	}

	history, err := fedHistory(s, fedEndpointRegion, root.SecretID)
	must.NoError(t, err)
	must.Len(t, 4, history.Items)
	for i, item := range history.Items {
		must.Eq(t, structs.FederationPair{Epoch: 1, Version: uint64(4 - i)}, item.Pair)
	}
}

// A history entry at the highest version, and then a pointer there, leave no
// next pair: Current and OriginCheck still answer, with the pointer, no next
// pair and a warning that names the overflow, and a publish is refused with
// a conflict that names it.
func TestFederationEndpoint_NextPairOverflow(t *testing.T) {
	ci.Parallel(t)

	s, root := startFederationEndpointServer(t, []string{fedEndpointRegion})
	kv, err := federationJS(t, s).KeyValue(t.Context(), bus.FederationConfigBucket)
	must.NoError(t, err)
	key := newFedTestKey(t)
	d := pruneDigest("a")
	top := structs.FederationPointer{Epoch: 1, Version: math.MaxUint64, Digest: d, Object: structs.FederationObjectName(1, math.MaxUint64, d)}

	for _, tc := range []struct {
		name    string
		write   func(t *testing.T)
		pointer *structs.FederationPointer
	}{
		{name: "a history entry at the highest version", write: func(t *testing.T) {
			entry, err := json.Marshal(structs.FederationHistoryEntry{Signer: key.id, Time: time.Now().UTC()})
			must.NoError(t, err)
			_, err = kv.Put(t.Context(), structs.FederationHistoryKey(1, math.MaxUint64), entry)
			must.NoError(t, err)
		}},
		{name: "a pointer at the highest version", pointer: &top, write: func(t *testing.T) {
			value, err := json.Marshal(top)
			must.NoError(t, err)
			_, err = kv.Put(t.Context(), structs.FederationCurrentKey, value)
			must.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.write(t)

			current, err := fedCurrent(s, fedEndpointRegion, root.SecretID)
			must.NoError(t, err)
			must.Eq(t, tc.pointer, current.Pointer)
			must.Eq(t, structs.FederationPair{}, current.Next)
			must.Len(t, 1, current.Warnings)
			must.StrContains(t, current.Warnings[0], "the next pair would overflow")

			check, err := fedOriginCheck(s, fedEndpointRegion, root.SecretID)
			must.NoError(t, err)
			must.Eq(t, tc.pointer, check.Pointer)
			must.Len(t, 1, check.Warnings)
			must.StrContains(t, check.Warnings[0], "the next pair would overflow")

			pair := structs.FederationPair{Epoch: 1, Version: 1}
			envelope, digest := fedTestPackage(t, fedServerLineage(t, s), fedPackageFiles("overflow", ""), ".", pair, key)
			_, err = fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, envelope, digest, pair, key))
			must.ErrorContains(t, err, "409,")
			must.ErrorContains(t, err, "the next pair would overflow")
		})
	}
}

// federationNextPair takes the version after the pointer's, in the recorded
// epoch when that is higher, and never a pair at or below the highest pair of
// the history; without a pointer it takes the version after the history's,
// in the recorded epoch too.
func TestFederationNextPair(t *testing.T) {
	ci.Parallel(t)

	pointer := func(epoch, version uint64) *structs.FederationPointer {
		return &structs.FederationPointer{Epoch: epoch, Version: version}
	}
	pair := func(epoch, version uint64) *structs.FederationPair {
		return &structs.FederationPair{Epoch: epoch, Version: version}
	}
	for _, tc := range []struct {
		name     string
		pointer  *structs.FederationPointer
		recorded uint64
		history  *structs.FederationPair
		want     structs.FederationPair
		err      string
	}{
		{name: "nothing", want: structs.FederationPair{Epoch: 1, Version: 1}},
		{name: "a recorded epoch", recorded: 2, want: structs.FederationPair{Epoch: 2, Version: 1}},
		{name: "a pointer", pointer: pointer(1, 3), history: pair(1, 3), want: structs.FederationPair{Epoch: 1, Version: 4}},
		{name: "a promotion still to raise the pointer", pointer: pointer(1, 3), recorded: 2, history: pair(1, 3),
			want: structs.FederationPair{Epoch: 2, Version: 4}},
		{name: "no pointer after versions", history: pair(1, 5), want: structs.FederationPair{Epoch: 1, Version: 6}},
		{name: "no pointer in a promoted epoch", recorded: 3, history: pair(3, 2), want: structs.FederationPair{Epoch: 3, Version: 3}},
		{name: "a recorded epoch above the history", recorded: 3, history: pair(2, 7), want: structs.FederationPair{Epoch: 3, Version: 8}},
		{name: "a history above the recorded epoch", recorded: 2, history: pair(4, 2), want: structs.FederationPair{Epoch: 4, Version: 3}},
		{name: "a pointer of a promoted epoch below a version of the history", pointer: pointer(2, 2), recorded: 2, history: pair(2, 5),
			want: structs.FederationPair{Epoch: 2, Version: 6}},
		{name: "a pointer above the versions and below the epoch of the history", pointer: pointer(1, 7), history: pair(2, 3),
			want: structs.FederationPair{Epoch: 2, Version: 8}},
		{name: "a raised pointer", pointer: pointer(3, 5), recorded: 3, history: pair(1, 5), want: structs.FederationPair{Epoch: 3, Version: 6}},
		{name: "a pointer below the history", pointer: pointer(1, 2), history: pair(1, 5), want: structs.FederationPair{Epoch: 1, Version: 6}},
		{name: "the pointer's version can't be raised", pointer: pointer(1, math.MaxUint64), err: "can't be raised"},
		{name: "the history's version can't be raised", history: pair(1, math.MaxUint64), err: "can't be raised"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := federationNextPair(tc.pointer, tc.recorded, tc.history)
			if tc.err != "" {
				must.ErrorIs(t, err, errFederationNextPairOverflow)
				must.ErrorContains(t, err, tc.err)
				must.Eq(t, structs.FederationPair{}, got)
				return
			}
			must.NoError(t, err)
			must.Eq(t, tc.want, got)
		})
	}
}

// What a publish stays above is the highest epoch and the highest version of
// the history keys, each by itself: the versions 2.1 and 2.2 beside 1.1 to
// 1.5 give 2.5, so that the next version is above every version published.
func TestFederationHistoryCeiling(t *testing.T) {
	ci.Parallel(t)

	key := func(epoch, version uint64) fedHistoryKey {
		return fedHistoryKey{pointer: structs.FederationPointer{Epoch: epoch, Version: version}}
	}
	must.Nil(t, federationHistoryCeiling(nil))
	must.Eq(t, &structs.FederationPair{Epoch: 1, Version: 5}, federationHistoryCeiling([]fedHistoryKey{key(1, 5), key(1, 4)}))
	must.Eq(t, &structs.FederationPair{Epoch: 2, Version: 5},
		federationHistoryCeiling([]fedHistoryKey{key(1, 4), key(1, 5), key(2, 1), key(2, 2)}))
	must.Eq(t, &structs.FederationPair{Epoch: 3, Version: 6}, federationHistoryCeiling([]fedHistoryKey{key(3, 6), key(1, 2)}))
}

// The next pair a server reads of a config is above every version of its
// history, also where the versions started again in a later epoch: 1.1 to
// 1.5, then 2.1 with the pointer on it, give 2.6, not 2.2.
func TestFederationConfigView_NextAboveEveryVersion(t *testing.T) {
	ci.Parallel(t)

	s, _ := startFederationEndpointServer(t, []string{fedEndpointRegion})
	js := federationJS(t, s)
	ctx := t.Context()

	putFederationHistory(t, js, 1, 5)
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)
	_, err = kv.Put(ctx, structs.FederationHistoryKey(2, 1), historyEntry(t))
	must.NoError(t, err)
	d := pruneDigest("d")
	putFederationPointer(t, js, structs.FederationPointer{Epoch: 2, Version: 1, Digest: d, Object: structs.FederationObjectName(2, 1, d)})

	view, err := readFederationConfig(ctx, js)
	must.NoError(t, err)
	must.Eq(t, structs.FederationPair{Epoch: 2, Version: 6}, view.next)
}

// The history key of a pair is written only when it does not exist: a write
// whose history key exists keeps the entry there and returns the history
// error, the version being published. After the pruning purged the key, the
// next write of it passes.
func TestFederationWrite_HistoryCreateOnly(t *testing.T) {
	ci.Parallel(t)

	s, _ := startFederationEndpointServer(t, []string{fedEndpointRegion})
	js := federationJS(t, s)
	ctx := t.Context()
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)
	configStream, err := js.Stream(ctx, bus.FederationConfigStream)
	must.NoError(t, err)

	d := pruneDigest("h")
	pointer := structs.FederationPointer{Epoch: 1, Version: 1, Digest: d, Object: structs.FederationObjectName(1, 1, d)}
	historyKey := structs.FederationHistoryKey(1, 1)
	entry := func(message string) structs.FederationHistoryEntry {
		return structs.FederationHistoryEntry{Signer: pruneDigest("c"), Message: message, Time: time.Now().UTC()}
	}
	existing, err := json.Marshal(entry("the existing entry"))
	must.NoError(t, err)
	existingRevision, err := kv.Put(ctx, historyKey, existing)
	must.NoError(t, err)

	w := federationWrite{js: js, pointer: pointer, envelope: []byte("package"), entry: entry("the new entry")}
	written, historyErr, err := w.write(ctx)
	must.NoError(t, err)
	must.Positive(t, written)
	must.ErrorIs(t, historyErr, jetstream.ErrKeyExists)
	must.ErrorContains(t, historyErr, historyKey)
	must.ErrorContains(t, historyErr, "exists already and was kept")
	got, err := kv.Get(ctx, historyKey)
	must.NoError(t, err)
	must.Eq(t, existingRevision, got.Revision())
	must.True(t, bytes.Equal(existing, got.Value()), must.Sprintf("history entry %s", got.Value()))

	// The pruning purges by subject: a key so purged is written again.
	for _, k := range []string{structs.FederationCurrentKey, historyKey} {
		must.NoError(t, configStream.Purge(ctx, jetstream.WithPurgeSubject(federationKeyPrefix+k)))
	}
	written, historyErr, err = w.write(ctx)
	must.NoError(t, err)
	must.Positive(t, written)
	must.NoError(t, historyErr)
	got, err = kv.Get(ctx, historyKey)
	must.NoError(t, err)
	var stored structs.FederationHistoryEntry
	must.NoError(t, json.Unmarshal(got.Value(), &stored))
	must.Eq(t, "the new entry", stored.Message)
}

// A value on the history key of the pair that is no history entry, which the
// next pair does not count, is replaced by the entry of the write, at the
// revision read, and a warning is logged; the version is published with its
// history entry and no history error.
func TestFederationWrite_HistoryKeyNoEntry(t *testing.T) {
	ci.Parallel(t)

	s, _ := startFederationEndpointServer(t, []string{fedEndpointRegion})
	js := federationJS(t, s)
	ctx := t.Context()
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	must.NoError(t, err)

	d := pruneDigest("a")
	pointer := structs.FederationPointer{Epoch: 1, Version: 1, Digest: d, Object: structs.FederationObjectName(1, 1, d)}
	historyKey := structs.FederationHistoryKey(1, 1)
	junk, err := kv.Put(ctx, historyKey, []byte(jetStreamAPIAnswer))
	must.NoError(t, err)

	var logs bytes.Buffer
	logger := hclog.New(&hclog.LoggerOptions{Output: &logs, Level: hclog.Warn})
	entry := structs.FederationHistoryEntry{Signer: pruneDigest("c"), Message: "the new entry", Time: time.Now().UTC()}
	w := federationWrite{js: js, pointer: pointer, envelope: []byte("package"), entry: entry, logger: logger}
	written, historyErr, err := w.write(ctx)
	must.NoError(t, err)
	must.Positive(t, written)
	must.NoError(t, historyErr)

	got, err := kv.Get(ctx, historyKey)
	must.NoError(t, err)
	must.True(t, got.Revision() > junk, must.Sprintf("the revision %d of the history key, the junk's %d", got.Revision(), junk))
	var stored structs.FederationHistoryEntry
	must.NoError(t, json.Unmarshal(got.Value(), &stored))
	must.Eq(t, "the new entry", stored.Message)
	must.StrContains(t, logs.String(), "replaced a value on a history key that was no history entry")
	must.StrContains(t, logs.String(), "history_key="+historyKey)
}

// The refusal of a package says what its statements name, and nothing a
// signer chose the form of: a lineage is quoted only when it is an id as the
// servers make them, any other value is counted, and so are the lineages
// above the few a message holds.
func TestFederationStatementLineages(t *testing.T) {
	ci.Parallel(t)

	const digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	statement := func(digest, lineage string) sign.Signature {
		optional := map[string]string{}
		if lineage != "" {
			optional["rigger.lineage"] = lineage
		}
		raw, err := json.Marshal(map[string]any{
			"critical": map[string]any{"image": map[string]string{"docker-manifest-digest": digest}},
			"optional": optional,
		})
		must.NoError(t, err)
		return sign.Signature{Payload: string(raw)}
	}
	a, b := "11111111-2222-3333-4444-555555555555", "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	long := strings.Repeat("x", 4096)

	must.Eq(t, "none of them names a lineage", federationStatementLineages(digest, nil))
	must.Eq(t, "none of them names a lineage", federationStatementLineages(digest, []sign.Signature{statement(digest, "")}))
	must.Eq(t, "they name the lineage "+a, federationStatementLineages(digest, []sign.Signature{statement(digest, a)}))
	must.Eq(t, "they name the lineage "+a+", "+b,
		federationStatementLineages(digest, []sign.Signature{statement(digest, b), statement(digest, a), statement(digest, a)}))
	must.Eq(t, "they name 2 values that are no lineage of a config (not quoted)",
		federationStatementLineages(digest, []sign.Signature{statement(digest, long), statement(digest, "a lineage\nof mine")}))
	got := federationStatementLineages(digest, []sign.Signature{statement(digest, long), statement(digest, a)})
	must.Eq(t, "they name the lineage "+a+" and 1 value that is no lineage of a config (not quoted)", got)
	must.Eq(t, "none of them names a lineage",
		federationStatementLineages(digest, []sign.Signature{statement("sha256:"+strings.Repeat("2", 64), a)}))

	// More lineages than a message holds are counted.
	var many []sign.Signature
	for i := range 40 {
		many = append(many, statement(digest, fmt.Sprintf("%08d-2222-3333-4444-555555555555", i)))
	}
	must.Eq(t, "they name the lineage 00000000-2222-3333-4444-555555555555, 00000001-2222-3333-4444-555555555555, "+
		"00000002-2222-3333-4444-555555555555 and 37 more", federationStatementLineages(digest, many))
}

// unansweredPointerJS is a JetStream whose bucket of the pointer gives no
// answer to the write of the key current: the write waits for the end of its
// time and fails with it. With stored the pointer is written before, as when
// only the answer is lost; with other that value is written in its place, as
// by another publish.
type unansweredPointerJS struct {
	jetstream.JetStream
	stored bool
	other  []byte
	// then, when set, runs after the pointer is stored and before the
	// write fails: what another publish does meanwhile.
	then func()
	// failGets, when set, is how many reads of an object fail before one
	// answers; below zero, every read fails.
	failGets *atomic.Int64
}

// ObjectStore is the object store of the packages, whose reads fail as
// failGets says.
func (j unansweredPointerJS) ObjectStore(ctx context.Context, bucket string) (jetstream.ObjectStore, error) {
	store, err := j.JetStream.ObjectStore(ctx, bucket)
	if err != nil || j.failGets == nil {
		return store, err
	}
	return unreadableObjectStore{ObjectStore: store, left: j.failGets}, nil
}

// errUnreadableObject is the error of a read unreadableObjectStore fails.
var errUnreadableObject = errors.New("the object gave no answer")

type unreadableObjectStore struct {
	jetstream.ObjectStore
	left *atomic.Int64
}

func (o unreadableObjectStore) GetBytes(ctx context.Context, name string, opts ...jetstream.GetObjectOpt) ([]byte, error) {
	switch left := o.left.Load(); {
	case left < 0:
		return nil, errUnreadableObject
	case left > 0:
		o.left.Add(-1)
		return nil, errUnreadableObject
	}
	return o.ObjectStore.GetBytes(ctx, name, opts...)
}

func (j unansweredPointerJS) KeyValue(ctx context.Context, bucket string) (jetstream.KeyValue, error) {
	kv, err := j.JetStream.KeyValue(ctx, bucket)
	if err != nil {
		return nil, err
	}
	return unansweredPointerKV{KeyValue: kv, js: j}, nil
}

type unansweredPointerKV struct {
	jetstream.KeyValue
	js unansweredPointerJS
}

func (k unansweredPointerKV) Create(ctx context.Context, key string, value []byte, opts ...jetstream.KVCreateOpt) (uint64, error) {
	if key != structs.FederationCurrentKey {
		return k.KeyValue.Create(ctx, key, value, opts...)
	}
	return k.unanswered(ctx, func(ctx context.Context, value []byte) error {
		_, err := k.KeyValue.Create(ctx, key, value, opts...)
		return err
	}, value)
}

func (k unansweredPointerKV) Update(ctx context.Context, key string, value []byte, revision uint64) (uint64, error) {
	if key != structs.FederationCurrentKey {
		return k.KeyValue.Update(ctx, key, value, revision)
	}
	return k.unanswered(ctx, func(ctx context.Context, value []byte) error {
		_, err := k.KeyValue.Update(ctx, key, value, revision)
		return err
	}, value)
}

// unanswered stores what the fake says and returns at the end of the time of
// the write, with its error.
func (k unansweredPointerKV) unanswered(ctx context.Context, store func(context.Context, []byte) error, value []byte) (uint64, error) {
	if k.js.other != nil {
		value = k.js.other
	}
	if k.js.stored || k.js.other != nil {
		if err := store(context.WithoutCancel(ctx), value); err != nil {
			return 0, err
		}
		if k.js.then != nil {
			k.js.then()
		}
	}
	<-ctx.Done()
	return 0, ctx.Err()
}

// A write of the pointer that gets no answer may be stored all the same. The
// write reads the pointer again: when it is its own, or the pointer of the
// next version, which only follows a pointer of this pair, the version is
// published and gets its history key, each within its own time, as the time
// of the pointer write is used up. When it is not written, or is another
// pointer, the write fails as one to retry and no history key is written.
//
// A pointer that is stored ends with its history key. Another publish of
// the same pair and digest writes the same pointer value, and only the one
// whose pointer passed writes the history key: so this write creates it, and
// the version is its own, whatever the object holds or even when the object
// can't be read again, which the caller is warned of. A history key that is
// there already is the other publish's: a conflict when the object holds
// its envelope, the replaced object a refused pointer reports when it holds
// this write's, or can't be read.
//
// A pointer of the next version does not say whose pointer of this pair was
// stored: with another object of the pair in the packages, the package of a
// publish with another digest, this write claims nothing.
func TestFederationWrite_PointerUnanswered(t *testing.T) {
	ci.Parallel(t)

	d := pruneDigest("9")
	pointerOf := func(version uint64, digest string) []byte {
		raw, err := json.Marshal(structs.FederationPointer{
			Epoch: 1, Version: version, Digest: digest, Object: structs.FederationObjectName(1, version, digest),
		})
		must.NoError(t, err)
		return raw
	}
	historyKey := structs.FederationHistoryKey(1, 1)

	type meanwhile func(t *testing.T, js jetstream.JetStream)
	// supersede is a publish of the version through another server after
	// the pointer was stored: the key current moves on.
	supersede := func(version uint64) meanwhile {
		return func(t *testing.T, js jetstream.JetStream) {
			kv, err := js.KeyValue(t.Context(), bus.FederationConfigBucket)
			must.NoError(t, err)
			_, err = kv.Put(t.Context(), structs.FederationCurrentKey, pointerOf(version, pruneDigest("e")))
			must.NoError(t, err)
		}
	}
	// otherObject is another publish of the same pair and digest that
	// wrote the object last.
	otherObject := func(t *testing.T, js jetstream.JetStream) {
		store, err := js.ObjectStore(t.Context(), bus.FederationPackagesBucket)
		must.NoError(t, err)
		_, err = store.PutBytes(t.Context(), structs.FederationObjectName(1, 1, d), []byte("the package of another publish"))
		must.NoError(t, err)
	}
	// otherHistory is another publish of the same pair whose pointer
	// passed: it wrote the history key.
	otherHistory := func(t *testing.T, js jetstream.JetStream) {
		kv, err := js.KeyValue(t.Context(), bus.FederationConfigBucket)
		must.NoError(t, err)
		raw, err := json.Marshal(structs.FederationHistoryEntry{Signer: pruneDigest("b"), Message: "another publish", Time: time.Now().UTC()})
		must.NoError(t, err)
		_, err = kv.Create(t.Context(), historyKey, raw)
		must.NoError(t, err)
	}

	// otherPackage is the object of another publish of the pair, with
	// another digest.
	otherPackage := func(digest string) meanwhile {
		return func(t *testing.T, js jetstream.JetStream) {
			store, err := js.ObjectStore(t.Context(), bus.FederationPackagesBucket)
			must.NoError(t, err)
			_, err = store.PutBytes(t.Context(), structs.FederationObjectName(1, 1, digest), []byte("another package"))
			must.NoError(t, err)
		}
	}
	all := func(steps ...meanwhile) meanwhile {
		return func(t *testing.T, js jetstream.JetStream) {
			for _, step := range steps {
				step(t, js)
			}
		}
	}

	const (
		published      = iota
		retry          // 503, no history key
		conflict       // 409, no history key
		replaced       // errFederationObjectReplaced, the history key of the other publish
		otherPublished // 409, the history key of the other publish
	)
	const (
		warnsReplaced = "wrote the object"
		warnsUnread   = "could not be read again"
	)
	tests := []struct {
		name       string
		first      bool // the key current does not exist yet: the pointer is created
		stored     bool
		other      []byte
		then       meanwhile
		failGets   int64 // reads of the object that fail first; below zero, all
		want       int
		warning    string // what the caller is warned of, "" for nothing
		superseded bool   // the pointer is that of the next version at the end
	}{
		{name: "the first pointer is stored", first: true, stored: true},
		{name: "a later pointer is stored", stored: true},
		{name: "the pointer is stored and the next version published", stored: true, then: supersede(2), superseded: true},
		{name: "the pointer is not stored", want: retry},
		{name: "the first pointer is not stored", first: true, want: retry},
		{name: "another pointer is stored", other: pointerOf(1, pruneDigest("f")), want: retry},
		{name: "a pointer two versions later", stored: true, then: supersede(3), want: retry},
		{name: "the object of another publish", stored: true, then: otherObject, warning: warnsReplaced},
		{name: "the object and the history key of another publish", stored: true, then: all(otherObject, otherHistory), want: otherPublished},
		{name: "the history key of another publish", stored: true, then: otherHistory, want: replaced},
		{name: "the object is read at the third try", stored: true, failGets: 2},
		{name: "the object can't be read", stored: true, failGets: -1, warning: warnsUnread},
		{name: "the object can't be read and the history key of another publish", stored: true, failGets: -1, then: otherHistory, want: replaced},
		{name: "the next version after the pointer of another package of the pair", other: pointerOf(1, pruneDigest("f")),
			then: all(otherPackage(pruneDigest("f")), supersede(2)), want: conflict},
		{name: "the next version after the pointer, and a package left of the pair", stored: true,
			then: all(otherPackage(pruneDigest("f")), supersede(2)), want: conflict},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)

			s, _ := startFederationEndpointServer(t, []string{fedEndpointRegion})
			js := federationJS(t, s)
			ctx := t.Context()
			kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
			must.NoError(t, err)

			pointer := structs.FederationPointer{Epoch: 1, Version: 1, Digest: d, Object: structs.FederationObjectName(1, 1, d)}
			var revision uint64
			if !tc.first {
				revision, err = kv.Put(ctx, structs.FederationCurrentKey, []byte("no pointer"))
				must.NoError(t, err)
			}

			fake := unansweredPointerJS{JetStream: js, stored: tc.stored, other: tc.other}
			if tc.then != nil {
				fake.then = func() { tc.then(t, js) }
			}
			if tc.failGets != 0 {
				fake.failGets = &atomic.Int64{}
				fake.failGets.Store(tc.failGets)
			}
			var (
				logs     bytes.Buffer
				warnings []string
			)
			w := federationWrite{
				js:       fake,
				revision: revision, pointer: pointer, envelope: []byte("package"),
				entry:   structs.FederationHistoryEntry{Signer: pruneDigest("c"), Message: "unanswered", Time: time.Now().UTC()},
				logger:  hclog.New(&hclog.LoggerOptions{Output: &logs, Level: hclog.Warn}),
				warn:    func(msg string) { warnings = append(warnings, msg) },
				timeout: 2 * time.Second,
			}
			written, historyErr, err := w.write(ctx)

			if tc.want != published {
				must.Error(t, err)
				must.SliceEmpty(t, warnings)
				history, getErr := kv.Get(ctx, historyKey)
				if tc.want == replaced || tc.want == otherPublished {
					must.NoError(t, getErr)
					must.StrContains(t, string(history.Value()), "another publish")
				} else {
					must.ErrorIs(t, getErr, jetstream.ErrKeyNotFound, must.Sprintf("the history key holds %v", history))
				}
				if tc.want == replaced {
					must.ErrorIs(t, err, errFederationObjectReplaced)
					return
				}
				code, _, ok := structs.CodeFromRPCCodedErr(err)
				must.True(t, ok, must.Sprintf("not a coded error: %v", err))
				wantCode := http.StatusServiceUnavailable
				if tc.want == conflict || tc.want == otherPublished {
					wantCode = http.StatusConflict
				}
				must.Eq(t, wantCode, code, must.Sprint(err))
				return
			}

			must.NoError(t, err)
			must.NoError(t, historyErr)
			if tc.warning == "" {
				must.SliceEmpty(t, warnings)
			} else {
				must.SliceLen(t, 1, warnings)
				must.StrContains(t, warnings[0], tc.warning)
			}
			current, err := kv.Get(ctx, structs.FederationCurrentKey)
			must.NoError(t, err)
			var got structs.FederationPointer
			must.NoError(t, json.Unmarshal(current.Value(), &got))
			next := structs.FederationPair{Epoch: 1, Version: 2}
			if tc.superseded {
				// The revision of the pointer this write stored is gone:
				// the answer is the revision of the history key it
				// wrote, the last thing the publish stored.
				history, err := kv.Get(ctx, historyKey)
				must.NoError(t, err)
				must.Eq(t, history.Revision(), written)
				must.Positive(t, written)
				must.Eq(t, uint64(2), got.Version)
				next.Version = 3
			} else {
				must.Eq(t, current.Revision(), written)
				must.Eq(t, pointer, got)
			}

			history, err := kv.Get(ctx, historyKey)
			must.NoError(t, err)
			var stored structs.FederationHistoryEntry
			must.NoError(t, json.Unmarshal(history.Value(), &stored))
			must.Eq(t, "unanswered", stored.Message)
			must.StrContains(t, logs.String(), "the write of the pointer failed, but the pointer is written")

			// The next pair follows, as after an answered write.
			view, err := readFederationConfig(ctx, js)
			must.NoError(t, err)
			must.Eq(t, next, view.next)
		})
	}
}

// Reading needs federation read, the origin check federation publish.
func TestFederationEndpoint_ACL(t *testing.T) {
	ci.Parallel(t)

	s, root := startFederationEndpointServer(t, []string{fedEndpointRegion})
	pair := structs.FederationPair{Epoch: 1, Version: 1}
	key := newFedTestKey(t)
	envelope, digest := fedTestPackage(t, fedServerLineage(t, s), fedPackageFiles("acl", ""), ".", pair, key)
	_, err := fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, envelope, digest, pair, key))
	must.NoError(t, err)
	object := structs.FederationObjectName(1, 1, digest)

	reader := mock.CreatePolicyAndToken(t, s.State(), 1001, "fed-read", `federation { policy = "read" }`)
	publisher := mock.CreatePolicyAndToken(t, s.State(), 1003, "fed-publish", `federation { policy = "publish" }`)
	denied := mock.CreatePolicyAndToken(t, s.State(), 1005, "fed-deny", `federation { policy = "deny" }`)

	for _, token := range []string{"", denied.SecretID} {
		_, err = fedCurrent(s, fedEndpointRegion, token)
		must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
		_, err = fedHistory(s, fedEndpointRegion, token)
		must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
		_, err = fedPackage(s, fedEndpointRegion, token, object)
		must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
		_, err = fedOriginCheck(s, fedEndpointRegion, token)
		must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
	}

	for _, token := range []string{reader.SecretID, publisher.SecretID} {
		current, err := fedCurrent(s, fedEndpointRegion, token)
		must.NoError(t, err)
		must.NotNil(t, current.Pointer)
		history, err := fedHistory(s, fedEndpointRegion, token)
		must.NoError(t, err)
		must.Len(t, 1, history.Items)
		pkg, err := fedPackage(s, fedEndpointRegion, token, object)
		must.NoError(t, err)
		must.True(t, bytes.Equal(envelope, pkg.Package))
	}

	_, err = fedOriginCheck(s, fedEndpointRegion, reader.SecretID)
	must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())

	check, err := fedOriginCheck(s, fedEndpointRegion, publisher.SecretID)
	must.NoError(t, err)
	must.Eq(t, fedEndpointRegion, check.Region)
	must.NotNil(t, check.Pointer)
	must.Eq(t, pair.Version, check.Pointer.Version)
	must.False(t, check.Mirror)

	// A name that is no object name, and one of no object.
	_, err = fedPackage(s, fedEndpointRegion, reader.SecretID, "../etc")
	must.ErrorContains(t, err, "object name")
	_, err = fedPackage(s, fedEndpointRegion, reader.SecretID, structs.FederationObjectName(9, 9, digest))
	must.ErrorContains(t, err, "not found")
}

// A mirror region answers Current, History and Package from its own copy of
// fed-config and fed-packages: after a publish in the origin, a server of the
// mirror region reads the same pointer, marked as a mirror, the same history
// entry and the same envelope.
func TestFederationEndpoint_ReadsInMirror(t *testing.T) {
	regions := []string{"eu", "us"}
	servers := startFederationRegions(t, "eu", regions...)
	js := federationJSByRegion(t, servers)
	waitFederationStreams(t, servers, js, "eu", regions)

	publisher := mock.CreatePolicyAndToken(t, servers["eu"].State(), 1001, "fed-publish", `federation { policy = "publish" }`)
	mirror := servers["us"]
	reader := mock.CreatePolicyAndToken(t, mirror.State(), 1001, "fed-read", `federation { policy = "read" }`)

	pair := structs.FederationPair{Epoch: 1, Version: 1}
	key := newFedTestKey(t)
	envelope, digest := fedTestPackage(t, fedServerLineage(t, servers["eu"]), fedPackageFiles("mirror", ""), ".", pair, key)
	published, err := fedPublish(servers["eu"], fedPublishRequest("eu", publisher.SecretID, envelope, digest, pair, key))
	must.NoError(t, err)
	origin, err := fedHistory(servers["eu"], "eu", publisher.SecretID)
	must.NoError(t, err)
	must.Len(t, 1, origin.Items)

	// The pointer, its history key and the object reach the mirrors in their
	// own time: the reads wait for all three.
	var current *structs.FederationCurrentResponse
	var history *structs.FederationHistoryResponse
	var pkg *structs.FederationPackageResponse
	waitFederation(t, func() error {
		var err error
		current, err = fedCurrent(mirror, "us", reader.SecretID)
		if err != nil {
			return fmt.Errorf("current: %w", err)
		}
		if current.Pointer == nil || *current.Pointer != published.Pointer {
			return fmt.Errorf("current: the pointer %+v, want %+v", current.Pointer, published.Pointer)
		}
		history, err = fedHistory(mirror, "us", reader.SecretID)
		if err != nil {
			return fmt.Errorf("history: %w", err)
		}
		if len(history.Items) == 0 {
			return errors.New("history: no item yet")
		}
		pkg, err = fedPackage(mirror, "us", reader.SecretID, published.Pointer.Object)
		if err != nil {
			return fmt.Errorf("package: %w", err)
		}
		return nil
	})

	must.Eq(t, "us", current.Region)
	must.Eq(t, "eu", current.Origin)
	must.True(t, current.Mirror)
	must.SliceEmpty(t, current.Warnings)
	must.Eq(t, structs.FederationPair{Epoch: 1, Version: 2}, current.Next)
	must.Eq(t, origin.Items, history.Items)
	must.Eq(t, pair, history.Items[0].Pair)
	must.Eq(t, key.id, history.Items[0].Signer)
	must.True(t, bytes.Equal(envelope, pkg.Package))
}

// Without the federation block every method says so.
func TestFederationEndpoint_NotConfigured(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, nil)
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	region := s.Region()

	const want = "federation is not configured"
	_, err := fedPublish(s, &structs.FederationPublishRequest{WriteRequest: structs.WriteRequest{Region: region}})
	must.ErrorContains(t, err, want)
	_, err = fedCurrent(s, region, "")
	must.ErrorContains(t, err, want)
	_, err = fedHistory(s, region, "")
	must.ErrorContains(t, err, want)
	_, err = fedPackage(s, region, "", "1.1-sha256:"+strings.Repeat("0", 64))
	must.ErrorContains(t, err, want)
	_, err = fedOriginCheck(s, region, "")
	must.ErrorContains(t, err, want)
}

// A publish checks again that its server leads the region after it took the
// mutex and right before the writes: a server that lost the leadership in
// between refuses with a retryable error and writes nothing.
func TestFederationPublish_LeadershipLost(t *testing.T) {
	ci.Parallel(t)

	// The first leads checks of a publish answer true, the later ones false.
	var calls, leads atomic.Int32
	s, root := startFederationEndpointServer(t, []string{fedEndpointRegion}, func(c *Config) {
		c.federationPublishIsLeader = func() bool { return calls.Add(1) <= leads.Load() }
	})
	js := federationJS(t, s)
	key := newFedTestKey(t)
	pair := structs.FederationPair{Epoch: 1, Version: 1}
	envelope, digest := fedTestPackage(t, fedServerLineage(t, s), fedPackageFiles("leader", ""), ".", pair, key)
	req := fedPublishRequest(fedEndpointRegion, root.SecretID, envelope, digest, pair, key)

	for _, tc := range []struct {
		name  string
		leads int32
	}{
		{name: "after the mutex", leads: 0},
		{name: "right before the writes", leads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls.Store(0)
			leads.Store(tc.leads)
			_, err := fedPublish(s, req)
			must.ErrorContains(t, err, "503,this server no longer leads the region")
			must.Eq(t, tc.leads+1, calls.Load())
			mustNoFederationWrite(t, js)
		})
	}

	// Leading throughout, the same publish passes.
	calls.Store(0)
	leads.Store(2)
	_, err := fedPublish(s, req)
	must.NoError(t, err)
	must.Eq(t, 2, calls.Load())
}

// Another server publishes the same pair with the same digest (other
// signatures) between the last leadership check of a publish and its
// pointer. The revision check lets one pointer and one history key through.
// When the refused publish wrote the object last, it holds the refused
// envelope: the refused publish says so. When the other server wrote it
// last, the refused publish is a plain pointer race.
func TestFederationPublish_SameObjectInTheWindow(t *testing.T) {
	ci.Parallel(t)

	var step atomic.Pointer[func(string)]
	s, root := startFederationEndpointServer(t, []string{fedEndpointRegion}, func(c *Config) {
		c.federationPublishStep = func(name string) {
			if f := step.Load(); f != nil {
				(*f)(name)
			}
		}
	})
	js := federationJS(t, s)
	store, err := js.ObjectStore(t.Context(), bus.FederationPackagesBucket)
	must.NoError(t, err)
	kv, err := js.KeyValue(t.Context(), bus.FederationConfigBucket)
	must.NoError(t, err)

	files := fedPackageFiles("window", "")
	other, refused := newFedTestKey(t), newFedTestKey(t)

	// The writes of the other server: its object, or its pointer and
	// history key.
	otherObject := func(name string, envelope []byte) {
		_, err := store.PutBytes(t.Context(), name, envelope)
		must.NoError(t, err)
	}
	otherPointer := func(pointer structs.FederationPointer) {
		value, err := json.Marshal(pointer)
		must.NoError(t, err)
		_, err = kv.Put(t.Context(), structs.FederationCurrentKey, value)
		must.NoError(t, err)
		entry, err := json.Marshal(structs.FederationHistoryEntry{Signer: other.id, Time: time.Now().UTC()})
		must.NoError(t, err)
		_, err = kv.Put(t.Context(), structs.FederationHistoryKey(pointer.Epoch, pointer.Version), entry)
		must.NoError(t, err)
	}

	for _, tc := range []struct {
		name string
		pair structs.FederationPair
		// otherLast: the other server writes its object after the refused
		// publish wrote its own.
		otherLast bool
		want      string
	}{
		{name: "the refused envelope is written last", pair: structs.FederationPair{Epoch: 1, Version: 1},
			want: "and it does: another publish of the pair 1.1 won the pointer"},
		{name: "the other envelope is written last", pair: structs.FederationPair{Epoch: 1, Version: 2}, otherLast: true,
			want: "the pointer changed while the pair 1.2 was published"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			otherEnvelope, digest := fedTestPackage(t, fedServerLineage(t, s), files, ".", tc.pair, other)
			refusedEnvelope, _ := fedTestPackage(t, fedServerLineage(t, s), files, ".", tc.pair, refused)
			pointer := structs.FederationPointer{Epoch: tc.pair.Epoch, Version: tc.pair.Version, Digest: digest,
				Object: structs.FederationObjectName(tc.pair.Epoch, tc.pair.Version, digest)}

			hook := func(name string) {
				switch {
				case name == "object" && !tc.otherLast:
					otherObject(pointer.Object, otherEnvelope)
				case name == "pointer":
					if tc.otherLast {
						otherObject(pointer.Object, otherEnvelope)
					}
					otherPointer(pointer)
				}
			}
			step.Store(&hook)
			defer step.Store(nil)

			_, err := fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, refusedEnvelope, digest, tc.pair, refused))
			must.ErrorContains(t, err, "409,")
			must.ErrorContains(t, err, tc.want)

			stored, err := store.GetBytes(t.Context(), pointer.Object)
			must.NoError(t, err)
			wantStored := refusedEnvelope
			if tc.otherLast {
				wantStored = otherEnvelope
			}
			must.True(t, bytes.Equal(wantStored, stored))

			history, err := fedHistory(s, fedEndpointRegion, root.SecretID)
			must.NoError(t, err)
			must.Eq(t, tc.pair, history.Items[0].Pair)
			must.Eq(t, other.id, history.Items[0].Signer)
		})
	}
}

// A reload changes the federation block while a publish is checked: the
// origin moves away, or the regions or the allowed kinds the package was
// checked for change. Right before its writes the publish reads the block
// again and refuses with a conflict, writing nothing: no object, the pointer
// and the history as they were. A reload between the object and the pointer
// is caught by the check right before the pointer: the object stays, the
// pointer and the history are as they were.
func TestFederationPublish_BlockChangedWhileChecked(t *testing.T) {
	ci.Parallel(t)

	regions := []string{fedEndpointRegion, "us"}
	var step atomic.Pointer[func(string)]
	s, root := startFederationEndpointServer(t, regions, func(c *Config) {
		c.federationPublishStep = func(name string) {
			if f := step.Load(); f != nil {
				(*f)(name)
			}
		}
	})
	js := federationJS(t, s)
	store, err := js.ObjectStore(t.Context(), bus.FederationPackagesBucket)
	must.NoError(t, err)
	key := newFedTestKey(t)

	first := structs.FederationPair{Epoch: 1, Version: 1}
	envelope, digest := fedTestPackage(t, fedServerLineage(t, s), fedPackageFiles("v1", ""), ".", first, key)
	published, err := fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, envelope, digest, first, key))
	must.NoError(t, err)
	original := s.federationConfig()

	second := structs.FederationPair{Epoch: 1, Version: 2}
	envelope2, digest2 := fedTestPackage(t, fedServerLineage(t, s), fedPackageFiles("v2", ""), ".", second, key)

	moved := &config.FederationConfig{Origin: "us", Regions: regions}
	kinds := &config.FederationConfig{Origin: fedEndpointRegion, Regions: regions, AllowedKinds: []string{"DNSRecord"}}
	const wantMoved = "409,the origin moved to us"
	const wantKinds = "409,the regions or the allowed kinds of the federation changed"
	object2 := structs.FederationObjectName(second.Epoch, second.Version, digest2)
	for _, tc := range []struct {
		name string
		// step is the step of the publish the reload runs at: "check" before
		// the writes, "pointer" between the object and the pointer.
		step string
		cfg  *config.FederationConfig
		want string
	}{
		{name: "the origin moves away before the writes", step: "check", cfg: moved, want: wantMoved},
		{name: "the allowed kinds change before the writes", step: "check", cfg: kinds, want: wantKinds},
		{name: "the origin moves away before the pointer", step: "pointer", cfg: moved, want: wantMoved},
		{name: "the allowed kinds change before the pointer", step: "pointer", cfg: kinds, want: wantKinds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(func() { must.NoError(t, s.reloadFederation(original)) })
			hook := func(name string) {
				if name != tc.step {
					return
				}
				// The RPC runs in its own goroutine: no FailNow here.
				if err := s.reloadFederation(tc.cfg); err != nil {
					t.Errorf("reloading the federation block: %v", err)
				}
			}
			step.Store(&hook)
			defer step.Store(nil)

			_, err := fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, envelope2, digest2, second, key))
			must.ErrorContains(t, err, tc.want)

			_, err = store.GetBytes(t.Context(), object2)
			if tc.step == "pointer" {
				// The object of the refused pointer stays (federationWrite.write
				// says how long); removed here, so the next case starts
				// without it.
				must.NoError(t, err)
				must.NoError(t, store.Delete(t.Context(), object2))
			} else {
				must.ErrorIs(t, err, jetstream.ErrObjectNotFound)
			}
			current, err := fedCurrent(s, fedEndpointRegion, root.SecretID)
			must.NoError(t, err)
			must.NotNil(t, current.Pointer)
			must.Eq(t, published.Pointer, *current.Pointer)
			history, err := fedHistory(s, fedEndpointRegion, root.SecretID)
			must.NoError(t, err)
			must.Len(t, 1, history.Items)
			must.Eq(t, first, history.Items[0].Pair)
		})
	}

	// With the block as it was, the same publish passes.
	_, err = fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, envelope2, digest2, second, key))
	must.NoError(t, err)
}

// A package that branches on rigger.region without leaving a configuration
// package in any region passes: each region is checked with its own region.
func TestFederationPublish_BranchOnRegion(t *testing.T) {
	ci.Parallel(t)

	s, root := startFederationEndpointServer(t, []string{fedEndpointRegion, "us"})
	key := newFedTestKey(t)
	pair := structs.FederationPair{Epoch: 1, Version: 1}

	files := fedPackageFiles("branch", "")
	files["modules/ns/team.namespace.hcl"] = &fstest.MapFile{
		Data: []byte("namespace \"team\" {\n  description = rigger.region == \"us\" ? \"the team in us\" : \"the team\"\n}\n"),
	}
	envelope, digest := fedTestPackage(t, fedServerLineage(t, s), files, ".", pair, key)

	_, err := fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, envelope, digest, pair, key))
	must.NoError(t, err)
}

// A region file of a region the federation does not list is read by no
// region: the publish passes and warns, naming the file.
func TestFederationPublish_RegionFileOfNoRegion(t *testing.T) {
	ci.Parallel(t)

	s, root := startFederationEndpointServer(t, []string{fedEndpointRegion, "us"})
	key := newFedTestKey(t)
	pair := structs.FederationPair{Epoch: 1, Version: 1}

	files := fedPackageFiles("regions", "")
	files["regions/us.vars.hcl"] = &fstest.MapFile{Data: []byte("# no values\n")}
	files["regions/usa.vars.hcl"] = &fstest.MapFile{Data: []byte("# no values\n")}
	envelope, digest := fedTestPackage(t, fedServerLineage(t, s), files, ".", pair, key)

	resp, err := fedPublish(s, fedPublishRequest(fedEndpointRegion, root.SecretID, envelope, digest, pair, key))
	must.NoError(t, err)
	must.Len(t, 1, resp.Warnings)
	must.StrContains(t, resp.Warnings[0], "regions/usa.vars.hcl")
	must.StrNotContains(t, resp.Warnings[0], "regions/us.vars.hcl")
}
