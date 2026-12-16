// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca/rigger/fetch"
)

var errCacheCleanArgs = errors.New("rigger cache clean takes no arguments")

// newCacheCommand is rigger cache clean [--all].
func (a *app) newCacheCommand() *cobra.Command {
	var all bool

	clean := &cobra.Command{
		Use:   "clean",
		Short: "Remove from the cache what is fetched or extracted again",
		Long: `Remove from the cache of the program (RIGGER_CACHE_DIR, else the cache
directory of the user) the trees of commits and the layers of OCI
registries, which are extracted again when they are needed, the trees of
the index of the global registry but the one used last, and what a run that
was killed left. The mirrors of git repositories and the imported bundles
are kept: without a network a version is installed from a bundle, and a
tree is extracted again from the mirror of a repository that is reached.

With --all remove everything in the cache: every repository is cloned
again, every bundle has to be imported again.

The program cleans on its own only the trees of the index it no longer
uses and what a killed run left. A run of the program that uses the cache
while it is cleaned may fail.`,
		Example: `  rigger cache clean
  rigger cache clean --all`,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return errCacheCleanArgs
			}

			return nil
		},
		RunE: func(*cobra.Command, []string) error {
			dir, err := cacheDir()
			if err != nil {
				return err
			}

			removed, err := fetch.New(dir).Clean(all)
			if err != nil {
				return err
			}

			_, err = fmt.Fprintf(a.stdout, "removed %d entries of the cache %s\n", removed, dir)

			return err
		},
	}

	clean.Flags().BoolVar(&all, "all", false, "remove everything in the cache: the mirrors and the bundles too")

	return newGroup(&cobra.Command{
		Use:   "cache",
		Short: "The cache of the program: import, clean",
		Long:  `The cache of fetched repositories, registries and bundles of the program.`,
	}, a.newCacheImportCommand(), clean)
}

// newCacheImportCommand is rigger cache import <file>: the modules of a
// bundle into the cache, for a machine without a network.
func (a *app) newCacheImportCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "import <file>",
		Short: "Put the modules of a bundle into the cache",
		Long: `Check each module of a bundle against the digest its manifest names and put
them into the cache of the program, all or none. Without a network a stack
that uses them then syncs, validates and renders from the cache, and norca
rigger packs it from there. Into a cluster: norca rigger bundle import.`,
		Example: `  rigger cache import platform.riggerbundle`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return importBundle(cmd.Context(), a.logger, a.stdout, args[0])
		},
	}
}
