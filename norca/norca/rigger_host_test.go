// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
)

// The hosts of Rigger that need no release request (design/
// rig-integration.md 4.3): the cluster, the secret store and the local store,
// through the endpoints of the server with the token given. The install of a
// module through the hosts is tested in command/agent, where the release
// requests are converted as on a real server.
func TestRiggerHosts_ClusterSecretsStore(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanup := TestACLServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	h := &riggerHosts{srv: s, token: root.SecretID, namespace: structs.DefaultNamespace}
	ctx := context.Background()

	info, err := riggerCluster{h}.Info(ctx)
	must.NoError(t, err)
	must.Eq(t, s.Region(), info.Region)

	names, err := riggerCluster{h}.Namespaces(ctx)
	must.NoError(t, err)
	must.SliceContains(t, names, structs.DefaultNamespace)

	// A secret is made once: a second Ensure without overwrite keeps it.
	secrets := riggerSecrets{h}
	written, err := secrets.Ensure(ctx, host.Secret{Path: "rigger/test", Items: map[string]host.Sensitive{"token": host.NewSensitive("one")}})
	must.NoError(t, err)
	must.True(t, written)

	written, err = secrets.Ensure(ctx, host.Secret{Path: "rigger/test", Items: map[string]host.Sensitive{"token": host.NewSensitive("two")}})
	must.NoError(t, err)
	must.False(t, written)

	stored, err := secrets.Read(ctx, "", "rigger/test")
	must.NoError(t, err)
	must.Eq(t, "one", stored.Items["token"].Reveal())

	written, err = secrets.Ensure(ctx, host.Secret{Path: "rigger/test", Overwrite: true, Items: map[string]host.Sensitive{"token": host.NewSensitive("three")}})
	must.NoError(t, err)
	must.True(t, written)

	_, err = secrets.Read(ctx, "", "rigger/missing")
	must.True(t, errors.Is(err, host.ErrNotFound), must.Sprintf("err %v", err))

	// A token without rights on the secret store is refused.
	weak := mock.CreatePolicyAndToken(t, s.State(), 1100, "jobs-only", `namespace "default" { capabilities = ["read-job"] }`)
	_, err = riggerSecrets{&riggerHosts{srv: s, token: weak.SecretID, namespace: structs.DefaultNamespace}}.Read(ctx, "", "rigger/test")
	must.ErrorContains(t, err, "Permission denied")

	// The local store of the engine: keys under its directory only.
	store := riggerStore{dir: t.TempDir()}
	_, err = store.Get(ctx, "plans/a")
	must.True(t, errors.Is(err, host.ErrNotFound))
	must.NoError(t, store.Put(ctx, "plans/a", []byte("x")))
	data, err := store.Get(ctx, "plans/a")
	must.NoError(t, err)
	must.Eq(t, "x", string(data))
	must.NoError(t, store.Delete(ctx, "plans/a"))
	must.NoError(t, store.Delete(ctx, "plans/a"))
	must.Error(t, store.Put(ctx, "../outside", []byte("x")))

	// Without the conversion of release requests (set by the agent) there
	// is no engine.
	_, err = s.RiggerEngine(root.SecretID, structs.DefaultNamespace)
	must.ErrorContains(t, err, "can't be converted")
}

// A secret that names a namespace is written and read there, with the token
// of the caller; one that names none in the namespace of the engine (review
// 2026-11-28 R16: the secrets of a part that names its own namespace live in
// it).
func TestRiggerHosts_SecretNamespace(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanup := TestACLServer(t, nil)
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)

	must.NoError(t, s.fsm.State().UpsertNamespaces(1000, []*structs.Namespace{{Name: "data"}}))

	secrets := riggerSecrets{&riggerHosts{srv: s, token: root.SecretID, namespace: structs.DefaultNamespace}}
	ctx := t.Context()

	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		_, err := secrets.Ensure(ctx, host.Secret{Namespace: "data", Path: "admin", Items: map[string]host.Sensitive{"pw": host.NewSensitive("of data")}})

		return err
	})))

	stored, err := secrets.Read(ctx, "data", "admin")
	must.NoError(t, err)
	must.Eq(t, "of data", stored.Items["pw"].Reveal())

	_, err = secrets.Read(ctx, "", "admin")
	must.True(t, errors.Is(err, host.ErrNotFound), must.Sprintf("the secret of data is in the namespace of the engine: %v", err))

	// Only the namespace a token may write: one of default only is refused
	// in data.
	weak := mock.CreatePolicyAndToken(t, s.State(), 1100, "default-secrets",
		`namespace "default" { policy = "write" }`)
	_, err = riggerSecrets{&riggerHosts{srv: s, token: weak.SecretID, namespace: structs.DefaultNamespace}}.Ensure(ctx,
		host.Secret{Namespace: "data", Path: "other", Items: map[string]host.Sensitive{"pw": host.NewSensitive("x")}})
	must.ErrorContains(t, err, "Permission denied")
}

// The data of Rigger is in <data_dir>/rigger, or for a server without a data
// directory (a dev agent) in a temporary directory made once: never relative
// to the working directory of the agent, where a dev agent wrote it before.
func TestServer_RiggerDir(t *testing.T) {
	ci.Parallel(t)

	dataDir := t.TempDir()
	withData := &Server{config: &Config{DataDir: dataDir}}

	dir, err := withData.riggerDir()
	must.NoError(t, err)
	must.Eq(t, filepath.Join(dataDir, "rigger"), dir)

	dev := &Server{config: &Config{}}

	dir, err = dev.riggerDir()
	must.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	must.True(t, filepath.IsAbs(dir), must.Sprintf("%s is not absolute", dir))
	must.StrHasPrefix(t, filepath.Clean(os.TempDir()), dir)

	again, err := dev.riggerDir()
	must.NoError(t, err)
	must.Eq(t, dir, again, must.Sprint("the temporary directory is made once"))
}

// The log of Rigger goes into the hclog logger of the server.
func TestRiggerHosts_LogHandler(t *testing.T) {
	ci.Parallel(t)

	var lines []string
	logger := hclog.NewInterceptLogger(&hclog.LoggerOptions{Level: hclog.Info, Output: hclogDiscard{}})
	logger.RegisterSink(hclog.NewSinkAdapter(&hclog.LoggerOptions{
		Level:  hclog.Info,
		Output: lineWriter{&lines},
	}))

	l := slog.New(&hclogHandler{logger: logger}).With("module", "web").WithGroup("op")
	l.Debug("hidden")
	l.Info("started", "release", "web")

	must.Len(t, 1, lines)
	must.StrContains(t, lines[0], "started")
	must.StrContains(t, lines[0], "module=web")
	must.StrContains(t, lines[0], "op.release=web")
}

type hclogDiscard struct{}

func (hclogDiscard) Write(p []byte) (int, error) { return len(p), nil }

type lineWriter struct{ lines *[]string }

func (w lineWriter) Write(p []byte) (int, error) {
	*w.lines = append(*w.lines, string(p))
	return len(p), nil
}

// The warnings of the servers on an apply come back with the revision it
// made, for the user.
func TestRiggerReleases_ApplyWarnings(t *testing.T) {
	ci.Parallel(t)

	srv := &Server{config: &Config{
		Region: "global",
		ReleaseFromRendered: func(name string, _ *api.ReleaseApplyRequest, _ string) (*structs.ReleaseApplyRequest, error) {
			return &structs.ReleaseApplyRequest{Name: name}, nil
		},
	}}

	releases := riggerReleases{&riggerHosts{srv: srv, apply: func(_ *structs.ReleaseApplyRequest, reply *structs.ReleaseApplyResponse) error {
		reply.Revision, reply.Warnings = 3, []string{`quota "q" is in use`}

		return nil
	}}}

	rev, err := releases.Apply(t.Context(), host.ApplyRequest{Release: host.ReleaseRef{Namespace: "apps", Name: "web"}})
	must.NoError(t, err)
	must.Eq(t, 3, rev.Number)
	must.Eq(t, []string{`quota "q" is in use`}, rev.Warnings)
}

// The engines of a server have the limits of the library, the steps of an
// evaluation from the configuration when it sets them, and the errors of
// the steps name the setting.
func TestRiggerLimits(t *testing.T) {
	ci.Parallel(t)

	lib := rigger.DefaultLimits()

	limits := riggerLimits(0)
	must.Eq(t, lib.Steps, limits.Steps)
	must.Eq(t, lib.Duration, limits.Duration)
	must.Eq(t, "rigger.evaluation_max_steps of the server configuration", limits.Settings.Steps)

	must.Eq(t, 5000, riggerLimits(5000).Steps)
	must.Eq(t, lib.Steps, riggerLimits(-1).Steps)
}

// The stack of a secret is recorded with a secret the hosts create, as the
// label of norcaapi.SecretOwnerLabel, and read back; an overwrite keeps it
// and the other metadata (review of fix/rigger-review-2026-12-01, item B1).
func TestRiggerHosts_SecretOwner(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanup := TestACLServer(t, nil)
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)

	secrets := riggerSecrets{&riggerHosts{srv: s, token: root.SecretID, namespace: structs.DefaultNamespace}}
	ctx := t.Context()
	items := func(v string) map[string]host.Sensitive { return map[string]host.Sensitive{"pw": host.NewSensitive(v)} }

	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		_, err := secrets.Ensure(ctx, host.Secret{Path: "admin", Items: items("one"), Owner: "default/site"})

		return err
	})))

	stored, err := secrets.Read(ctx, "", "admin")
	must.NoError(t, err)
	must.Eq(t, "default/site", stored.Owner)

	written, err := secrets.Ensure(ctx, host.Secret{Path: "admin", Items: items("two"), Overwrite: true, Owner: "other/site"})
	must.NoError(t, err)
	must.True(t, written)

	stored, err = secrets.Read(ctx, "", "admin")
	must.NoError(t, err)
	must.Eq(t, "default/site", stored.Owner, must.Sprint("an overwrite changed the owner"))
	must.Eq(t, "two", stored.Items["pw"].Reveal())
}
