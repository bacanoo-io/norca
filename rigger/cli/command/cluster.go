// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/bacanoo-io/norca/norca/api"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/cli/internal/credstore"
	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"
	"github.com/bacanoo-io/norca/rigger/fetch"
)

// newClient returns a client of the Norca API configured as the norca
// command is: NORCA_ADDR, NORCA_TOKEN, NORCA_REGION and the TLS settings
// of the environment. A region given here wins.
func newClient(region string) (*api.Client, error) {
	cfg := api.DefaultConfig()
	if region != "" {
		cfg.Region = region
	}

	return api.NewClient(cfg)
}

// namespaceEnv is the namespace of the norca command and of rigger.
const namespaceEnv = "NORCA_NAMESPACE"

// defaultNamespace is the default of --namespace: NORCA_NAMESPACE, or else
// default (rigger help environment).
func defaultNamespace() string { return cmp.Or(os.Getenv(namespaceEnv), "default") }

// queryOptions and writeOptions are the options of a request of the API that
// ends when ctx is done.
func queryOptions(ctx context.Context) *api.QueryOptions {
	return (&api.QueryOptions{}).WithContext(ctx)
}

func writeOptions(ctx context.Context) *api.WriteOptions {
	return (&api.WriteOptions{}).WithContext(ctx)
}

// clusterRegion is the region a command evaluates in, the one its client
// talks to: region, which the command names (the region of a stack, or
// --region), else NORCA_REGION, else the region of the servers the client
// talks to (/v1/regions, which needs no token).
// A cluster that can't be asked is an error: the region is in the digest of
// a release, so a guess now and then would be an upgrade now and then. A
// cluster without a region is global.
func clusterRegion(ctx context.Context, client *api.Client, region string) (string, error) {
	if region = cmp.Or(region, api.DefaultConfig().Region); region != "" {
		return region, nil
	}

	region, err := norcaapi.NewCluster(client).Region(ctx)
	if err != nil {
		return "", fmt.Errorf("the region of the cluster (or give --region): %w", err)
	}

	return cmp.Or(region, globalRegion), nil
}

// globalRegion is the region of a cluster that names none.
const globalRegion = "global"

// clusterEngine returns an engine with the ports over the cluster of the
// client and the options opts; secrets live in namespace.
func clusterEngine(logger *slog.Logger, client *api.Client, namespace string, opts ...rigger.Option) (*rigger.Engine, error) {
	fetcher, err := newFetcher()
	if err != nil {
		return nil, err
	}

	return rigger.New(append([]rigger.Option{
		rigger.WithLogger(logger),
		rigger.WithFetcher(fetcher),
		rigger.WithJobDecoder(norcaapi.JobDecoder{}),
		rigger.WithResourceDecoder(norcaapi.ResourceDecoder{}),
		rigger.WithResourceChecker(norcaapi.ResourceChecker{}),
		rigger.WithKinds(norcaapi.Kinds()...),
		rigger.WithCluster(norcaapi.NewCluster(client)),
		rigger.WithReleases(norcaapi.NewReleases(client)),
		// One inspector per engine: an engine is made for one run of a command.
		rigger.WithServiceInspector(norcaapi.NewServiceInspector(client)),
		rigger.WithSecrets(norcaapi.NewSecrets(client, namespace)),
	}, opts...)...)
}

// cacheDir is the cache of the rigger program: RIGGER_CACHE_DIR, else
// rigger in the cache directory of the user. The program reads it; the
// core reads no environment (design 12.4).
func cacheDir() (string, error) {
	if dir := os.Getenv("RIGGER_CACHE_DIR"); dir != "" {
		return dir, nil
	}

	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}

	return filepath.Join(dir, "rigger"), nil
}

// newFetcher returns the fetcher of modules with its cache (RIGGER_CACHE_DIR)
// and the global registry (RIGGER_GLOBAL_REGISTRY, a git address or a
// directory).
func newFetcher() (*fetch.Fetcher, error) {
	dir, err := cacheDir()
	if err != nil {
		return nil, err
	}

	f := fetch.New(dir)
	f.SetCredentials(gitCredentials)
	f.SetOCICredentials(credentials{kind: credstore.OCI}.oci)

	if global := os.Getenv("RIGGER_GLOBAL_REGISTRY"); global != "" {
		f.SetGlobalRegistry(global)
	}

	return f, nil
}

// offlineEngine is an engine without a cluster: it loads, fetches and
// evaluates.
func offlineEngine(logger *slog.Logger) (*rigger.Engine, error) {
	fetcher, err := newFetcher()
	if err != nil {
		return nil, err
	}

	return rigger.New(
		rigger.WithLogger(logger),
		rigger.WithJobDecoder(norcaapi.JobDecoder{}),
		rigger.WithResourceDecoder(norcaapi.ResourceDecoder{}),
		rigger.WithResourceChecker(norcaapi.ResourceChecker{}),
		rigger.WithKinds(norcaapi.Kinds()...),
		rigger.WithFetcher(fetcher),
	)
}
