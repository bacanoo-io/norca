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
	"strings"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca/norca/api"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/cli/internal/credstore"
	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"
	"github.com/bacanoo-io/norca/rigger/fetch"
)

// clusterCommands are the commands that read or change a cluster, by their
// path under the root; a group stands for every command in it. Only norca
// rigger runs them (Program.Cluster): the rigger program writes, checks and
// publishes, and each of these prints the norca rigger command instead.
var clusterCommands = [][]string{
	{cmdStack, cmdPlan},
	{cmdStack, cmdApply},
	{cmdStack, cmdStatus},
	{cmdStack, cmdDestroy},
	{cmdInstall},
	{cmdRelease},
	{cmdOperation},
	{cmdRegistry},
	{cmdBundle, cmdImport},
}

// clusterAnnotation marks a command of the rigger program that runs as
// norca rigger only; its value is that command.
const clusterAnnotation = "rigger.norca.io/cluster"

// hintClusterCommands makes each command of clusterCommands under root one
// that runs nothing: it parses its flags and arguments as norca rigger does,
// so that the command it names is one that runs there, and then writes it
// (clusterHint).
func (a *app) hintClusterCommands(root *cobra.Command) {
	for _, path := range clusterCommands {
		if c, rest, err := root.Find(path); err == nil && c != root && len(rest) == 0 {
			a.hintCluster(c)
		}
	}
}

// hintCluster makes c, and each command in it, one that writes the norca
// rigger command to run instead.
func (a *app) hintCluster(c *cobra.Command) {
	if c.HasSubCommands() {
		for _, sub := range c.Commands() {
			a.hintCluster(sub)
		}

		return
	}

	path := strings.TrimPrefix(c.CommandPath(), c.Root().CommandPath())

	if c.Annotations == nil {
		c.Annotations = map[string]string{}
	}

	c.Annotations[clusterAnnotation] = "norca rigger" + path
	c.Short += " (norca rigger)"
	c.Long = c.CommandPath() + " talks to a cluster: run it as norca rigger" + path + ".\n\n" + c.Long
	c.RunE = a.clusterHint
}

// clusterHint is the run of a command of a cluster in the rigger program:
// it writes the norca rigger command of the arguments given, asks nothing of
// a cluster and fails.
func (a *app) clusterHint(cmd *cobra.Command, _ []string) error {
	if _, err := fmt.Fprintf(a.stderr, "%s talks to a cluster; run: norca rigger %s\n", cmd.CommandPath(), shellWords(a.args)); err != nil {
		return err
	}

	return errReported
}

// shellWords joins args into a command line a shell reads back as the
// same words: a word of other characters than letters, digits and
// _./=:,@%+- is put in single quotes, a single quote in it closed, escaped
// and opened again.
func shellWords(args []string) string {
	words := make([]string, 0, len(args))

	for _, arg := range args {
		plain := arg != "" && strings.IndexFunc(arg, func(r rune) bool {
			isWord := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'

			return !isWord && !strings.ContainsRune("_./=:,@%+-", r)
		}) < 0

		if plain {
			words = append(words, arg)

			continue
		}

		words = append(words, "'"+strings.ReplaceAll(arg, "'", `'\''`)+"'")
	}

	return strings.Join(words, " ")
}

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
// evaluates. It is the only engine of the program: what a cluster runs,
// the servers evaluate.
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
