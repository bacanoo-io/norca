// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca/rigger/cli/internal/credstore"
	"github.com/bacanoo-io/norca/rigger/fetch"
	"github.com/bacanoo-io/norca/rigger/oci"
)

var (
	errPublishTo = errors.New("module publish needs --to oci://<host>/<repository>")
	errNoVersion = errors.New("a module is published with the version of its metadata; it has none")
	// errOnePublishDir is the error of a publish given more than one directory.
	errOnePublishDir = errors.New("module publish takes one directory")
	errKeyWithTo     = errors.New("--key signs a version that is tagged in git; a publish to OCI (--to) signs nothing: " +
		"sign the module before with rigger key sign and commit the signature, it is pushed with the module")
	errPublishStack = errors.New("module publish --to publishes a module, and the directory holds a stack")
)

// newPublishCommand is rigger module publish [dir] --to oci://host/repository,
// or rigger module publish [dir] [--key name.key], which signs and tags the
// module in its git repository. The directory may be before or after the
// flags.
func (a *app) newPublishCommand() *cobra.Command {
	var to, key string

	cmd := &cobra.Command{
		Use:   "publish [dir]",
		Short: "Publish a module: tag it in git, or push it to an OCI registry",
		Long: `Publish the module in dir (default: the current one) with the version of its
metadata.

Without --to: sign the module with the private key of --key (its password in
RIGGER_KEY_PASSWORD), commit the signature and tag the version in its git
repository, with the git program (it must be on the PATH). Nothing is
pushed. The global registry lists only signed versions.

With --to oci://<host>/<repository>: validate the module and push it, with
its child modules and signatures, tagged with its version. Inside a git
repository the commit of HEAD is pushed, as it is tagged without --to, and
changes that are not committed are refused; outside one the files on disk,
and so without the git program (with a warning inside a repository).
A tag is never moved: a version the repository holds with other content is
refused. --key is refused with --to: sign with rigger key sign before.`,
		Example: `  rigger module publish --key release.key
  rigger module publish modules/web --to oci://registry.example.com/acme/web`,
		// An argument that is not read would publish another directory than
		// the one named.
		Args: oneDirectory(errOnePublishDir),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) > 0 {
				dir = args[0]
			}

			if to == "" {
				return publishGit(cmd.Context(), a.logger, a.stdout, a.stderr, dir, key)
			}

			return publish(cmd.Context(), a.logger, a.stdout, a.stderr, dir, to, key)
		},
	}

	cmd.Flags().StringVar(&to, "to", "", "the OCI repository: `oci://<host>/<repository>`; none: tag in git")
	cmd.Flags().StringVar(&key, keyFlag, "", "git: the private `key` the version is signed with (password in RIGGER_KEY_PASSWORD)")

	return cmd
}

// publish pushes the module in dir to an OCI repository, tagged with its
// version: its directories and those of its child modules, signatures
// included. It validates the module as publishGit does, and inside a git
// repository it pushes the commit of HEAD, not the files on disk. A tag is
// never moved: a version the repository holds already is pushed again only
// as the same content, which changes nothing.
func publish(ctx context.Context, logger *slog.Logger, stdout, stderr io.Writer, dir, to, key string) error {
	if key != "" {
		return errKeyWithTo
	}

	repo, ok := strings.CutPrefix(to, "oci://")
	if !ok || !strings.Contains(repo, "/") {
		return errPublishTo
	}

	if err := validateModule(ctx, logger, io.Discard, stderr, dir); err != nil {
		return err
	}

	mod, layer, err := ociContent(ctx, logger, stderr, dir)
	if err != nil {
		return err
	}

	client := oci.NewClient()
	client.SetCredentials(credentials{kind: credstore.OCI}.oci)

	done, err := publishedAlready(ctx, client, repo, mod)
	if err != nil {
		return fmt.Errorf("%s:%s: %w", to, mod.Version, err)
	}

	if done {
		_, err = fmt.Fprintf(stdout, "%s %s is published at %s:%s already\n", mod.Name, mod.Version, to, mod.Version)

		return err
	}

	manifest, err := client.Push(ctx, repo, mod, layer)
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(stdout, "published %s %s to %s:%s (%s)\n", mod.Name, mod.Version, to, mod.Version, manifest)

	return err
}

// ociContent reads what a publish to OCI pushes of the module in dir, and
// the layer of it. Inside a git repository it is the commit of HEAD, read and
// validated as publishGit reads it, with no change left that is not
// committed; outside one it is the files on disk. So it is without the git
// program, with a warning inside a repository.
func ociContent(ctx context.Context, logger *slog.Logger, stderr io.Writer, dir string) (oci.Module, []byte, error) {
	top, rel, err := repositoryOf(ctx, dir)

	switch {
	case errors.Is(err, errNotGit):
		return diskContent(ctx, logger, stderr, dir)
	case errors.Is(err, errNoGitProgram):
		warn(stderr, "%s is in a git repository and the git program is not on the PATH: the files on disk are published, not the commit of HEAD", dir)

		return diskContent(ctx, logger, stderr, dir)
	case err != nil:
		return oci.Module{}, nil, err
	}

	if err := checkCommitted(ctx, top, rel); err != nil {
		return oci.Module{}, nil, err
	}

	var (
		mod   oci.Module
		layer []byte
	)

	err = withHead(ctx, top, func(tree, commit string) error {
		h, err := readTree(ctx, logger, stderr, dir, tree, rel, commit)
		switch {
		case err != nil:
			return err
		case h.what != whatModule:
			return errPublishStack
		case h.version == "":
			return errNoVersion
		}

		// The child modules too: their changes would not be pushed either.
		if err := checkCommitted(ctx, top, h.dirs...); err != nil {
			return err
		}

		mod = oci.Module{Name: h.name, Version: h.version, Path: rel, Digest: h.digest}
		layer, err = oci.Layer(fetch.TreeFS(tree), h.dirs)

		return err
	})

	return mod, layer, err
}

// diskContent is ociContent of a module in no git repository: its files on
// disk.
func diskContent(ctx context.Context, logger *slog.Logger, stderr io.Writer, dir string) (oci.Module, []byte, error) {
	eng, err := offlineEngine(logger)
	if err != nil {
		return oci.Module{}, nil, err
	}

	m, diags, err := loadModule(ctx, eng, dir)
	if err != nil {
		return oci.Module{}, nil, err
	}

	if diags.HasErrors() {
		return oci.Module{}, nil, reportDiags(stderr, dir, diags)
	}

	md := m.Metadata()
	if md.Version == "" {
		return oci.Module{}, nil, errNoVersion
	}

	digest, err := m.Digest()
	if err != nil {
		return oci.Module{}, nil, err
	}

	root, dirs := m.Files()

	layer, err := oci.Layer(root, dirs)
	if err != nil {
		return oci.Module{}, nil, err
	}

	return oci.Module{Name: md.Name, Version: md.Version, Path: m.Dir(), Digest: digest}, layer, nil
}

// publishedAlready reports whether the tag of the version of mod in an OCI
// repository holds mod. A tag that holds anything else is an error: a tag is
// never moved (design 7.2). A read that is denied is no tag: registries
// answer so for a repository that is not there yet, and the push says
// whether the credentials may write it.
func publishedAlready(ctx context.Context, client *oci.Client, repo string, mod oci.Module) (bool, error) {
	m, _, err := client.Resolve(ctx, repo, mod.Version)
	switch {
	case errors.Is(err, oci.ErrNotFound), errors.Is(err, oci.ErrDenied):
		return false, nil
	case err != nil:
		return false, err
	}

	if got := oci.ModuleOf(m); got != mod {
		return false, fmt.Errorf("it holds %s %s with the digest %s: %w", got.Name, got.Version, got.Digest, errTagExists)
	}

	return true, nil
}
