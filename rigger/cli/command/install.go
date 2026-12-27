// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca/norca/api"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/source"
)

// installFlags are the flags of rigger install.
type installFlags struct {
	renderFlags

	// address is the source of the module when the argument names no
	// directory, or with -registry the name of a module of that registry;
	// empty for a module in the directory dir.
	address string
	// version is the version constraint of a module of an address.
	version string
	// registry is a registry of the cluster the servers install from.
	registry string
	name     string
	timeout  time.Duration
	adopt    bool
	// purgeSecrets is --purge-secrets.
	purgeSecrets bool
}

var (
	errInstallName           = errors.New("install needs --name, the name of the release")
	errInstallVersionDir     = errors.New("--version picks a version of a module by its address; a module in a directory is of the version it has")
	errInstallRegistryModule = errors.New("--registry needs the module, as the registry lists it: norca rigger install <name> --registry <registry>")
)

// newInstallCommand is rigger install <dir|source> --name x: one release of
// a module, a stack of one owned by no stack (design 10), installed by the
// servers of the cluster.
func (a *app) newInstallCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "install [dir|source] --name release",
		Short: "Install or upgrade one release of a module",
		Long: `Install or upgrade one release of a module, owned by no stack, through the
servers of the cluster: the module in the directory dir (default: the
current one), which is sent to them, or a module they fetch from a registry
they have synced (norca rigger registry sync): <namespace>/<name> of the
global registry, at the newest version that meets --version, or <name>
--registry <registry> from another. An argument is a directory when it is
there or starts with ./, ../ or /; else one that reads as a source is a
source (./norca/redis is the directory, norca/redis the module). The servers
take no git or oci:// address: use such a module in a stack, which goes to
them with every source it uses.`,
		Example: `  norca rigger install modules/web --name web --values values/dev.vars.hcl
  norca rigger install norca/nats --version "~> 1.2" --name nats --namespace apps
  norca rigger install norca/redis --name cache --var memory=512
  norca rigger install web --registry acme --name web`,
	}

	f := addInstallFlags(cmd)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := f.setArg(args); err != nil {
			return err
		}

		return serverInstall(cmd.Context(), a.logger, a.stdout, a.stderr, f)
	}

	return cmd
}

// addInstallFlags adds the flags of rigger install to cmd, and returns
// where they are read into.
func addInstallFlags(cmd *cobra.Command) *installFlags {
	f := &installFlags{}

	flags := cmd.Flags()
	flags.StringArrayVarP(&f.files, valuesFlag, "f", nil, "a `file` of values (*.vars.hcl); may be given more than once")
	flags.StringArrayVar(&f.vars, varFlag, nil, "a value, `name=value`; may be given more than once"+varSyntax)
	flags.StringVar(&f.name, "name", "", "name of the release")
	flags.StringVar(&f.namespace, namespaceFlag, defaultNamespace(), "namespace of the release (NORCA_NAMESPACE sets the default)")
	flags.StringVar(&f.region, regionFlag, "", "region of the release (default: the region of the cluster)")
	flags.StringVar(&f.version, versionFlag, "", `a module by its address: the version `+"`constraint`"+` ("~> 1.2"); none takes the newest`)
	flags.StringVar(&f.registry, "registry", "", "a registry of the cluster to install from; the argument is the module as it lists it")
	flags.DurationVar(&f.timeout, timeoutFlag, 0, "how long to wait until the release is ready (default: the server's)")
	flags.BoolVar(&f.adopt, adoptFlag, false, "take over a release another package manager applied or a stack owns")
	flags.BoolVar(&f.purgeSecrets, purgeSecretsFlag, false, purgeSecretsUsage)

	return f
}

// setArg reads the argument of install, after its flags. It is a module in
// a directory when it names one (or is missing: the current directory),
// else the address of a module (isModuleAddress); with --registry it is the
// name of a module of that registry.
func (f *installFlags) setArg(args []string) error {
	if len(args) > 1 {
		return fmt.Errorf("install takes one directory or source: %q is one argument too many", args[1])
	}

	if f.name == "" {
		return errInstallName
	}

	var arg string
	if len(args) == 1 {
		arg = args[0]
	}

	switch {
	case f.registry != "":
		if arg == "" {
			return errInstallRegistryModule
		}

		f.address = arg
	case arg == "":
		f.dir = "."
	case isModuleAddress(arg):
		f.address = arg
	default:
		f.dir = arg
	}

	if f.address == "" && f.version != "" {
		return errInstallVersionDir
	}

	return nil
}

// isModuleAddress reports whether arg is the address of a module rather
// than a directory: no path (explicitPath), and an address source.Parse
// reads (<namespace>/<name>, git, oci://, dir://). builtin/<name> is taken
// as an address too, so that its install fails with what the address says
// (source.ErrBuiltin: rigger has no built-in modules), not with a directory
// that is missing.
func isModuleAddress(arg string) bool {
	if !strings.Contains(arg, "/") || explicitPath(arg) {
		return false
	}

	_, err := source.Parse(arg, nil)

	return err == nil || errors.Is(err, source.ErrBuiltin)
}

// explicitPath reports whether arg is a path whatever else it reads as: it
// exists, starts with ./, ../ or /, or is absolute. Another argument that
// reads as an address is one, also when its first part is a directory here
// (norca/redis beside a directory norca/); ./norca/redis is the path.
func explicitPath(arg string) bool {
	if _, err := os.Stat(arg); err == nil {
		return true
	}

	slash := filepath.ToSlash(arg)

	return filepath.IsAbs(arg) || strings.HasPrefix(slash, "./") || strings.HasPrefix(slash, "../") || strings.HasPrefix(slash, "/")
}

// target is what the messages of an install name: the directory, or the
// address of the module.
func (f *installFlags) target() string {
	if f.address != "" {
		return f.address
	}

	return f.dir
}

// writeNextSteps writes the text of the output next_steps of a module after
// its install, below an empty line; nothing when it has none, or when it is
// sensitive (the engine and the servers leave it out then).
func writeNextSteps(w io.Writer, text string) error {
	text = strings.TrimRight(text, "\n")
	if strings.TrimSpace(text) == "" {
		return nil
	}

	_, err := fmt.Fprintf(w, "\n%s\n", text)

	return err
}

// errServerSource is the error of an install of an address the servers do
// not fetch from: they read only the registries they synced.
var errServerSource = errors.New("the servers fetch modules only from the registries of the cluster they have synced (norca rigger registry sync <name>): " +
	"install a module of a registered repository with --registry <name>, or use the module in a stack, which goes to them with its sources")

// moduleInstallRequest is the request of an install of a module the servers
// fetch: a module of a registry of the cluster (-registry), or of the
// global registry by its address <namespace>/<name>. The values are the
// caller's to add.
func moduleInstallRequest(f *installFlags) (*api.RiggerInstallRequest, error) {
	req := &api.RiggerInstallRequest{Release: f.name, Version: f.version, Adopt: f.adopt, PurgeSecrets: f.purgeSecrets, Timeout: f.timeout}

	if f.registry != "" {
		req.Registry, req.Module = f.registry, f.address

		return req, nil
	}

	src, err := source.Parse(f.address, nil)
	if err != nil {
		return nil, err
	}

	switch src.Kind {
	case source.KindGlobal:
		req.Registry, req.Module = api.RiggerGlobalRegistry, f.address
	case source.KindDirectory:
		return nil, fmt.Errorf("%s: %w", source.Redact(f.address), rigger.ErrDirectorySource)
	case source.KindGit, source.KindOCI:
		return nil, fmt.Errorf("%s: %w", source.Redact(f.address), errServerSource)
	}

	return req, nil
}
