// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/hashicorp/hcl/v2"
	"github.com/spf13/cobra"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/internal/atomicfile"
	"github.com/bacanoo-io/norca/rigger/source"
)

// stackFlags are the flags of rigger stack <command>.
type stackFlags struct {
	dir string
	// address is the source of a published stack, version its constraint
	// (design 7.5); empty for a stack in a directory.
	address string
	version string
	key     string
	files   []string
	vars    []string
	json    bool
	prune   bool
	adopt   bool
	// purgeSecrets is --purge-secrets.
	purgeSecrets bool
	upgrade      bool
	region       string
	// namespace is the namespace of a published stack on the servers (a
	// stack in a directory names its own).
	namespace string
}

// The commands of rigger stack.
const (
	cmdPlan    = "plan"
	cmdApply   = "apply"
	cmdStatus  = "status"
	cmdDestroy = "destroy"
	cmdSync    = "sync"
	cmdVendor  = "vendor"
)

// The flags of the stack commands, and of install, module render and the
// release commands.
const (
	valuesFlag    = "values"
	varFlag       = "var"
	regionFlag    = "region"
	namespaceFlag = "namespace"
	versionFlag   = "version"
	adoptFlag     = "adopt"
	keyFlag       = "key"
	pruneFlag     = "prune"
	timeoutFlag   = "timeout"

	purgeSecretsFlag = "purge-secrets"
)

const purgeSecretsUsage = "delete the secrets and the secret engines of a namespace that is deleted with it; without it nothing is changed when there are any"

// stackDoc is the help of a stack command and the flags it shows; it
// parses the others too, hidden, as each command took them all before.
type stackDoc struct {
	use, short, long, example string
	flags                     []string
}

// stackDocs are the stack commands, in the order of the help.
var stackDocs = []stackDoc{
	{
		use:   "sync [dir]",
		short: "Resolve, fetch and lock the versions of the modules of a stack",
		long: `Resolve the versions of the modules of the stack in dir (default: the
current directory), fetch and verify them, and write rigger.lock.hcl next to
the stack. A module keeps the version its lock pins while that version meets
its constraint; --upgrade takes the newest version that meets it.`,
		example: `  rigger stack sync
  rigger stack sync stacks/platform --upgrade`,
		flags: []string{"upgrade"},
	},
	{
		use:   "vendor [dir]",
		short: "Copy the modules and parts of sources into a synced stack",
		long: `Make the synced stack in dir (default: the current directory) one whose every
module and part is local, so that it loads and evaluates without a registry:
copy each module of a source into vendor/modules/<source>@<version>/ of the
stack (every character outside [A-Za-z0-9._-] written as _), a published
part into parts/<part>/, rewrite the source of each module and part block
to its copy, drop its version, and remove rigger.lock.hcl, which pins nothing
any more. A line for each source vendored; a stack vendored already does not
change.`,
		example: `  rigger stack sync && rigger stack vendor
  rigger stack vendor stacks/platform`,
	},
	{
		use:   "validate [dir|source]",
		short: "Evaluate a stack without a cluster",
		long: `Evaluate a stack without a cluster: with the values of --values and --var,
or, without them, with each value file of the stack: values/*.vars.hcl, and
examples/*.vars.hcl of a published stack (or with none, when it has none).
Each time the stack is evaluated in its region (global, when its rigger block
names none) with the values of regions/<region>.vars.hcl under them, and with
the file of each other region of regions/ in that region. Each file of
regions/ of the stack and of its parts is first checked alone against their
variables, so a value given here does not hide a wrong value of a region. A registry
validates a published stack the same way.`,
		example: `  rigger stack validate
  rigger stack validate stacks/platform --values values/dev.vars.hcl
  rigger stack validate acme/data-platform --version "~> 1.2"`,
		flags: []string{valuesFlag, varFlag, versionFlag},
	},
	{
		use:   "render [dir]",
		short: "Show what a region would get from a stack, without a cluster",
		long: `Pack the synced stack in dir (default: the current directory) as it is sent to
the servers, evaluate the package in the region of --region (default: the
region the stack names, else global) and print the resources of every
release as JSON: those of its modules, of its plain files and of its parts,
with the values of regions/<region>.vars.hcl of the stack and of each part
under those of --values and --var. Nothing is read from a cluster: node
attributes, the releases that exist and the defaults of the servers are not
known here, and a generated value is a random one, so a plan can differ.`,
		example: `  rigger stack render stacks/regions/eu --region eu
  rigger stack render --region us --values values/prod.vars.hcl --var replicas=3`,
		flags: []string{valuesFlag, varFlag, regionFlag},
	},
	{
		use:   "plan [dir|source]",
		short: "Show what an apply would change",
		long: `Send a stack to the servers of its cluster, which plan it: the releases an
apply installs, upgrades, keeps or removes, with the changes of their
resources. A stack in a directory is packed with every source it uses, as
stack render packs it; a published stack the servers fetch from the
registries they synced. The command exits with 2 when the plan has changes,
with 0 when it has none; a release to remove is a change only with --prune.

The stack is of the region its rigger block names, else of the region the
command talks to: --region, else NORCA_REGION, else the region of the agent.
The values of regions/<region>.vars.hcl of the stack go under those of
--values and --var; the plan names the file (Region values:).`,
		example: `  norca rigger stack plan --values values/prod.vars.hcl
  norca rigger stack plan acme/data-platform --version "~> 1.2" --values my.vars.hcl --json`,
		flags: []string{valuesFlag, varFlag, jsonFlag, pruneFlag, adoptFlag, purgeSecretsFlag, regionFlag, versionFlag, namespaceFlag},
	},
	{
		use:   "apply [dir|source]",
		short: "Plan a stack and apply it, release after release",
		long: `Send a stack to the servers of its cluster, which plan it and apply the plan,
release after release, as an operation whose log the command follows:
Ctrl-C cancels the operation before its next release; a second Ctrl-C
leaves it running (norca rigger operation follow). A stack in a directory is
packed with every source it uses. --prune uninstalls the releases the stack
owns and no longer has; --adopt takes over releases another package manager
applied or another stack owns. An apply that deletes a namespace with secrets
in it changes nothing without --purge-secrets, which deletes them too: they
can't be restored, also not by a rollback.`,
		example: `  norca rigger stack apply --values values/prod.vars.hcl
  norca rigger stack apply stacks/platform -f values/prod.vars.hcl --var replicas=3 --prune
  norca rigger stack apply acme/data-platform --version "~> 1.2" --namespace data`,
		flags: []string{valuesFlag, varFlag, jsonFlag, pruneFlag, adoptFlag, purgeSecretsFlag, regionFlag, versionFlag, namespaceFlag},
	},
	{
		use:   "status [dir|source]",
		short: "Show the releases of a stack, their revision and drift",
		long: `Show the releases the stack owns in its cluster, as its servers read them:
their revision, their status, the module and version they run, and whether
their resources drifted from what was applied.`,
		example: `  norca rigger stack status
  norca rigger stack status stacks/platform --json`,
		flags: []string{jsonFlag, regionFlag, versionFlag, namespaceFlag},
	},
	{
		use:   "destroy [dir|source]",
		short: "Uninstall the releases of a stack",
		long: `Uninstall the releases the stack owns in its cluster: its servers do it, as
an operation whose log the command follows. When it would delete a namespace
with secrets in it, nothing is uninstalled without --purge-secrets, which
deletes them too: they can't be restored.`,
		example: `  norca rigger stack destroy
  norca rigger stack destroy acme/data-platform --namespace data`,
		flags: []string{purgeSecretsFlag, regionFlag, versionFlag, namespaceFlag},
	},
	{
		use:   "publish [dir]",
		short: "Sign a stack, commit the signature and tag its version",
		long: `Validate a stack with metadata.hcl and its lock file, as stack validate
does (with the values of --values and --var, or, without them, with each of
its value files), then the commit of HEAD as a registry does: with the
value files of the commit only, examples/*.vars.hcl of a published stack,
since --values and --var are not published. Sign it with the private key of
--key (its password in RIGGER_KEY_PASSWORD), commit the signature and tag
the version in its git repository, with the git program (it must be on the
PATH). Nothing is pushed. A stack with a
variable without a default needs a value file under examples/ that gives it.`,
		example: `  rigger stack publish --key release.key
  rigger stack publish stacks/data-platform --values examples/shop.vars.hcl --key registry.key`,
		flags: []string{valuesFlag, varFlag, keyFlag},
	},
}

// newStackCommand is rigger stack and its commands.
func (a *app) newStackCommand() *cobra.Command {
	sub := make([]*cobra.Command, 0, len(stackDocs))
	for _, doc := range stackDocs {
		sub = append(sub, a.newStackSubcommand(doc))
	}

	return newGroup(&cobra.Command{
		Use:   "stack",
		Short: "Work with a stack: sync, vendor, validate, render, plan, apply, status, destroy, publish",
		Long: `The commands of a stack, a set of modules installed together, in the
directory dir (default: the current one).

Every stack command but sync, vendor, render and publish takes, instead of a directory, a
published stack: <namespace>/<name> of the global registry or a git address,
with --version "~> 1.2". An argument is a directory when it is there or starts
with ./, ../ or /; else one that reads as a source is a source. Nothing records the version a run took: --version is
the pin (an exact version, "1.2.3", runs that version each time). A version
of a git repository that no key signed is taken with a warning.

Plan, apply, status and destroy talk to a cluster and run as norca rigger:
the stack goes to the servers of the cluster, which evaluate it, a stack in
a directory packed with every source it uses; an apply or a destroy runs
there as an operation whose log the command follows.`,
	}, sub...)
}

// newStackSubcommand is one command of rigger stack.
func (a *app) newStackSubcommand(doc stackDoc) *cobra.Command {
	f := &stackFlags{}
	name, _, _ := strings.Cut(doc.use, " ")

	cmd := &cobra.Command{
		Use: doc.use, Short: doc.short, Long: doc.long, Example: doc.example,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := f.setDir(args); err != nil {
				return err
			}

			if f.address != "" && (name == cmdSync || name == cmdPublish || name == cmdVendor || name == cmdRender) {
				return fmt.Errorf("stack %s works on a stack in a directory", name)
			}

			fn := stackCommand(a.logger, a.stdout, a.stderr, name, f)
			if fn == nil {
				return fmt.Errorf("unknown stack command %q", name)
			}

			return fn(cmd.Context())
		},
	}

	flags := cmd.Flags()
	flags.StringArrayVarP(&f.files, valuesFlag, "f", nil, "a `file` of values of the stack (values/dev.vars.hcl); may be given more than once")
	flags.StringArrayVar(&f.vars, varFlag, nil, "a value of the stack, `name=value`; may be given more than once"+varSyntax)
	flags.BoolVar(&f.json, jsonFlag, false, "write the plan or the status as JSON; apply: one document with the plan and the outcomes")
	flags.BoolVar(&f.prune, pruneFlag, false, "uninstall the releases the stack owns and no longer has")
	flags.BoolVar(&f.adopt, adoptFlag, false, "take over releases another package manager applied or another stack owns")
	flags.BoolVar(&f.purgeSecrets, purgeSecretsFlag, false, purgeSecretsUsage)
	flags.StringVar(&f.region, regionFlag, "", "the region to talk to, for a stack that names none (default: NORCA_REGION, else the region of the agent)")
	flags.BoolVar(&f.upgrade, "upgrade", false, "take the newest version that meets each constraint, not the locked one")
	flags.StringVar(&f.version, versionFlag, "", `a published stack: the version `+"`constraint`"+` ("~> 1.2"); none takes the newest`)
	flags.StringVar(&f.namespace, namespaceFlag, "", "a published stack: the namespace of the stack on the servers (default: NORCA_NAMESPACE)")
	flags.StringVar(&f.key, keyFlag, "", "the private `key` the version is signed with (password in RIGGER_KEY_PASSWORD)")

	if name == cmdRender {
		flags.Lookup(regionFlag).Usage = "the `region` to render the stack in (default: the region the stack names, else global)"
	}

	showOnly(cmd, doc.flags...)

	return cmd
}

// stackCommand is the function of rigger stack <cmd>: the commands of a
// cluster (plan, apply, status, destroy) on its servers, the others here;
// nil for an unknown command.
func stackCommand(logger *slog.Logger, stdout, stderr io.Writer, cmd string, f *stackFlags) func(context.Context) error {
	return map[string]func(context.Context) error{
		cmdPublish:  func(ctx context.Context) error { return publishStack(ctx, logger, stdout, stderr, f) },
		cmdValidate: func(ctx context.Context) error { return validateStack(ctx, logger, stdout, stderr, f) },
		cmdSync:     func(ctx context.Context) error { return syncStack(ctx, logger, stdout, stderr, f) },
		cmdVendor:   func(ctx context.Context) error { return vendorStack(ctx, logger, stdout, stderr, f) },
		cmdRender:   func(ctx context.Context) error { return renderStack(ctx, logger, stdout, stderr, f) },
		cmdPlan:     func(ctx context.Context) error { return serverPlan(ctx, logger, stdout, stderr, f) },
		cmdApply:    func(ctx context.Context) error { return serverOperation(ctx, logger, stdout, stderr, f, false) },
		cmdStatus:   func(ctx context.Context) error { return serverStatus(ctx, logger, stdout, stderr, f) },
		cmdDestroy:  func(ctx context.Context) error { return serverOperation(ctx, logger, stdout, stderr, f, true) },
	}[cmd]
}

// setDir takes the one directory or source of a stack command, the current
// directory without one. An argument that names no path and reads as an
// address is the source of a published stack.
func (f *stackFlags) setDir(args []string) error {
	switch len(args) {
	case 0:
		f.dir = "."
	case 1:
		f.dir = args[0]
	default:
		return errOneStackDir
	}

	if isStackAddress(f.dir) {
		f.address = f.dir
	}

	return nil
}

var errOneStackDir = errors.New("a stack command takes one directory or the source of a published stack")

// isStackAddress reports whether arg is the source of a published stack
// rather than a directory: <namespace>/<name> or a git address, and not a
// path (explicitPath).
func isStackAddress(arg string) bool {
	if !strings.Contains(arg, "/") || explicitPath(arg) {
		return false
	}

	req, err := source.Parse(arg, nil)

	return err == nil && (req.Kind == source.KindGlobal || req.Kind == source.KindGit)
}

// loadStack loads the stack in dir, with the root it reads its modules
// from, and the values of the flags (files relative to the working
// directory).
func loadStack(ctx context.Context, eng *rigger.Engine, f *stackFlags) (*rigger.Stack, rigger.Values, hcl.Diagnostics, error) {
	if f.address != "" {
		s, diags := eng.FetchStack(ctx, f.address, f.version)
		if diags.HasErrors() {
			return s, nil, diags, nil
		}

		values, moreDiags := readValues(&renderFlags{files: f.files, vars: f.vars}, s.FormSchema())

		return s, values, append(diags, moreDiags...), nil
	}

	info, err := os.Stat(f.dir)
	if err != nil {
		return nil, nil, nil, err
	}

	if !info.IsDir() {
		return nil, nil, nil, fmt.Errorf("%s is not a directory", f.dir)
	}

	root, rel, err := moduleRoot(f.dir)
	if err != nil {
		return nil, nil, nil, err
	}

	s, diags := eng.LoadStack(ctx, os.DirFS(root), rel)
	if diags.HasErrors() {
		return s, nil, diags, nil
	}

	values, moreDiags := readValues(&renderFlags{files: f.files, vars: f.vars}, s.FormSchema())

	return s, values, append(diags, moreDiags...), nil
}

// validateStack evaluates a stack without a cluster: with the values of
// the flags, or with each of its value files (Stack.ValueFiles) when none
// are given.
func validateStack(ctx context.Context, logger *slog.Logger, stdout, stderr io.Writer, f *stackFlags) error {
	eng, err := offlineEngine(logger)
	if err != nil {
		return err
	}

	s, values, diags, err := loadStack(ctx, eng, f)
	if err != nil {
		return err
	}

	if diags.HasErrors() {
		return reportDiags(stderr, f.dir, diags)
	}

	if len(f.files) > 0 || len(f.vars) > 0 {
		diags = append(diags, eng.ValidateStack(ctx, s, values)...)
	} else {
		// Without -f and -var the values are those of the environment
		// only: they go over each value file, as they do in a plan.
		moreDiags, err := validateValueFiles(ctx, eng, s, values)
		if err != nil {
			return err
		}

		diags = append(diags, moreDiags...)
	}

	if len(diags) > 0 {
		if err := writeDiags(stderr, f.dir, diags); err != nil {
			return err
		}
	}

	if diags.HasErrors() {
		return errReported
	}

	_, err = fmt.Fprintf(stdout, "stack %s in %s is valid\n", s.Name(), f.dir)

	return err
}

// validateValueFiles evaluates a stack with each of its value files
// (Stack.ValueFiles: values/ and examples/), or without one when it has
// none: the rule of stack validate, stack publish and the indexer. The
// values of over win over those of a file; nil for none.
func validateValueFiles(ctx context.Context, eng *rigger.Engine, s *rigger.Stack, over rigger.Values) (hcl.Diagnostics, error) {
	files := s.ValueFiles()
	if len(files) == 0 {
		return eng.ValidateStack(ctx, s, over), nil
	}

	var diags hcl.Diagnostics

	for _, p := range files {
		src, err := s.ReadValueFile(p)
		if err != nil {
			return nil, err
		}

		vals, moreDiags := rigger.ParseValues(p, src)
		diags = append(diags, moreDiags...)

		if !moreDiags.HasErrors() {
			maps.Copy(vals, over)

			diags = append(diags, eng.ValidateStack(ctx, s, vals)...)
		}
	}

	return diags, nil
}

// errRefused is the result of a plan in which the servers would refuse a
// change: exit code 1. An apply of it stops before it writes anything.
var errRefused = errors.New("the servers would refuse a change of the plan (the lines refused: above)")

// planResult is the result of a plan: errRefused when the servers would
// refuse a change of it, errChanges (exit code 2) when it has changes (a
// release to remove is one only with prune, StackPlan.HasChanges).
func planResult(plan *rigger.StackPlan, prune bool) error {
	switch {
	case plan.Refused():
		return errRefused
	case plan.HasChanges(prune):
		return errChanges
	default:
		return nil
	}
}

// unvalued tells which variables of s without a default its value files do
// not give: `"who" (the stack has no value file)`, or `"who" in
// examples/a.vars.hcl` for each file that lacks one. A file that does not
// parse is left out: its own diagnostics say why.
func unvalued(s *rigger.Stack) ([]string, error) {
	var required []string

	for _, v := range s.Variables() {
		if v.Required {
			required = append(required, v.Name)
		}
	}

	files := s.ValueFiles()

	switch {
	case len(required) == 0:
		return nil, nil
	case len(files) == 0:
		return []string{quotedList(required) + " (the stack has no value file)"}, nil
	}

	var missing []string

	for _, p := range files {
		src, err := s.ReadValueFile(p)
		if err != nil {
			return nil, err
		}

		vals, diags := rigger.ParseValues(p, src)
		if diags.HasErrors() {
			continue
		}

		lacks := slices.DeleteFunc(slices.Clone(required), func(name string) bool {
			_, ok := vals[name]

			return ok
		})

		if len(lacks) > 0 {
			missing = append(missing, quotedList(lacks)+" in "+p)
		}
	}

	return missing, nil
}

// quotedList is names quoted and separated by commas.
func quotedList(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = strconv.Quote(name)
	}

	return strings.Join(quoted, ", ")
}

// appliedJSON is what stack apply --json writes: one document with the
// operation, its plan and what the apply did, release by release; the plan
// is the releases of the operation, in the shape of the outcomes.
type appliedJSON struct {
	Operation string                  `json:"operation,omitempty"`
	Plan      any                     `json:"plan"`
	Outcomes  []rigger.ReleaseOutcome `json:"outcomes"`
}

func writeAppliedJSON(w io.Writer, doc appliedJSON) error {
	if doc.Outcomes == nil {
		doc.Outcomes = []rigger.ReleaseOutcome{}
	}

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")

	return enc.Encode(doc)
}

// planSigns are the signs of the actions of a plan.
var planSigns = map[rigger.ReleaseAction]string{
	rigger.ActionInstall: "+", rigger.ActionUpgrade: "~", rigger.ActionUnchanged: "=",
	rigger.ActionRemove: "-", rigger.ActionDisabled: " ",
}

// writeChanges writes the warnings of the servers on a release and its
// changes per resource: the namespace of a resource outside that of the
// release, the action, the release it is taken from, the secrets that go with
// a namespace, why the servers would refuse it or did not check it, and the
// lines of a job's diff.
func writeChanges(w io.Writer, r rigger.ReleasePlan) {
	for _, s := range r.Warnings {
		_, _ = fmt.Fprintf(w, "      warning: %s\t\t\t\n", s)
	}

	for _, c := range r.Changes {
		name := c.Name
		if c.Namespace != "" && c.Namespace != r.Release.Namespace {
			name += " in " + c.Namespace
		}

		action := string(c.Action)

		switch c.Owner {
		case "":
		case host.Unowned:
			action += " (exists and no release owns it: taken over with --adopt)"
		default:
			action += " (taken over from release " + c.Owner + ", with --adopt)"
		}

		if c.Purge != "" {
			action += " (deletes its secrets too: " + c.Purge + ", with --" + purgeSecretsFlag + ")"
		}

		_, _ = fmt.Fprintf(w, "      %s %s: %s\t\t\t\n", c.Kind, name, action)

		if c.Error != "" {
			_, _ = fmt.Fprintf(w, "        refused: %s\t\t\t\n", c.Error)
		}

		if c.NotChecked != "" {
			_, _ = fmt.Fprintf(w, "        not checked: %s\t\t\t\n", c.NotChecked)
		}

		for _, line := range c.Diff {
			_, _ = fmt.Fprintf(w, "        %s\t\t\t\n", line)
		}
	}
}

// planAction is the action of the plan of a release for a person, with
// what the apply needs for it (--prune, --adopt) and what it keeps.
func planAction(r rigger.ReleasePlan, prune bool) string {
	action := string(r.Action)
	if r.Action == rigger.ActionRemove && !prune {
		action += " (with --prune)"
	}

	if r.TakesOver != "" {
		action += " (takes it over from " + r.TakesOver + ", with --adopt)"
	}

	// A disabled release the stack installed before stays as it is.
	if r.Action == rigger.ActionDisabled && r.Revision > 0 {
		action += fmt.Sprintf(" (stays installed, revision %d)", r.Revision)
	}

	// An upgrade of the same content repairs what drifted.
	if len(r.Drift) > 0 {
		action += " (drifted)"
	}

	return action
}

// writePlan writes a plan for a person, or as JSON.
func writePlan(w io.Writer, plan *rigger.StackPlan, asJSON, prune bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")

		return enc.Encode(plan)
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintf(tw, "stack %s, region %s\n", plan.Stack, plan.Region)

	if plan.RegionFile != "" {
		_, _ = fmt.Fprintf(tw, "Region values: %s\n", plan.RegionFile)
	}

	for _, r := range plan.Releases {
		_, _ = fmt.Fprintf(tw, "  %s %s\t%s\t%s\t%s %s\n", planSigns[r.Action], r.Release.Name, r.Release.Namespace, planAction(r, prune),
			r.Module.Name, r.Module.Version)

		for _, d := range r.Drift {
			_, _ = fmt.Fprintf(tw, "      drifted %s %s: %s\t\t\t\n", d.Kind, d.Name, d.Detail)
		}

		writeChanges(tw, r)
	}

	for _, s := range plan.Secrets {
		_, _ = fmt.Fprintf(tw, "  secret %s\t%s\t%s\t\n", s.Path, s.Namespace, s.Action)
	}

	if len(plan.Generate) > 0 {
		_, _ = fmt.Fprintf(tw, "  generate %s\t\t\t\n", strings.Join(plan.Generate, ", "))
	}

	if !plan.HasChanges(prune) {
		_, _ = fmt.Fprintln(tw, "nothing to do")
	}

	return tw.Flush()
}

// writeStatus writes the releases of a stack for a person, or as JSON.
func writeStatus(stdout io.Writer, status []rigger.ReleaseStatus, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")

		return enc.Encode(status)
	}

	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)

	for _, st := range status {
		rev := st.Revision
		drift := "in sync"

		if len(st.Drift) > 0 {
			drift = fmt.Sprintf("%d drifted", len(st.Drift))
		}

		_, _ = fmt.Fprintf(tw, "%s\t%s\trevision %d\t%s\t%s %s\t%s\n", rev.Release.Name, rev.Release.Namespace, rev.Number, rev.Status,
			rev.Module.Name, rev.Module.Version, drift)
	}

	return tw.Flush()
}

// syncStack resolves the versions of the modules of a stack, fetches and
// verifies them, and writes the lock file next to the stack (design 8.3).
func syncStack(ctx context.Context, logger *slog.Logger, stdout, stderr io.Writer, f *stackFlags) error {
	eng, err := offlineEngine(logger)
	if err != nil {
		return err
	}

	root, rel, err := moduleRoot(f.dir)
	if err != nil {
		return err
	}

	_, lock, diags := eng.SyncStack(ctx, os.DirFS(root), rel, f.upgrade)
	if diags.HasErrors() {
		return reportDiags(stderr, f.dir, diags)
	}

	if err := writeWarnings(stderr, f.dir, diags); err != nil {
		return err
	}

	p := filepath.Join(f.dir, lockFile)

	old, _ := os.ReadFile(filepath.Clean(p))
	if bytes.Equal(old, lock) {
		_, err := fmt.Fprintf(stdout, "%s is up to date\n", p)

		return err
	}

	// Never half written: nothing reads half a lock file, and a sync that
	// is cut would lose the versions the stack was locked to. The file is
	// kept in version control, not secret.
	if err := atomicfile.Write(p, lock, 0o644); err != nil {
		return err
	}

	_, err = fmt.Fprintf(stdout, "wrote %s\n", p)

	return err
}

// lockFile is the name of the lock file of a stack.
const lockFile = "rigger.lock.hcl"

// vendorStack makes the synced stack in the directory of the flags one whose
// every module and part is local (Engine.VendorStack): it writes the files
// of the vendored stack over those of the directory, a file that is the
// same left as it is, and removes the lock file, which pins nothing any
// more. Nothing else of the directory is removed. A line for each source
// vendored.
func vendorStack(ctx context.Context, logger *slog.Logger, stdout, stderr io.Writer, f *stackFlags) error {
	eng, err := offlineEngine(logger)
	if err != nil {
		return err
	}

	root, rel, err := moduleRoot(f.dir)
	if err != nil {
		return err
	}

	v, diags := eng.VendorStack(ctx, os.DirFS(root), rel)
	if diags.HasErrors() {
		return reportDiags(stderr, f.dir, diags)
	}

	if err := writeWarnings(stderr, f.dir, diags); err != nil {
		return err
	}

	for _, name := range slices.Sorted(maps.Keys(v.Files)) {
		if err := writeVendored(filepath.Join(f.dir, filepath.FromSlash(name)), v.Files[name]); err != nil {
			return err
		}
	}

	if err := os.Remove(filepath.Join(f.dir, lockFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	if len(v.Vendored) == 0 {
		_, err := fmt.Fprintf(stdout, "nothing to vendor: every module and part of the stack in %s is local\n", f.dir)

		return err
	}

	for _, src := range v.Vendored {
		what := src.Release
		if src.Part {
			what = "the part " + src.Release
		}

		if _, err := fmt.Fprintf(stdout, "vendored %s (%s %s) into %s\n", what, src.Source, src.Version, src.Dir); err != nil {
			return err
		}
	}

	return nil
}

// writeVendored writes a file of a vendored stack at p, unless it holds
// that content already. The files are of version control, not secret.
func writeVendored(p string, data []byte) error {
	if old, err := os.ReadFile(filepath.Clean(p)); err == nil && bytes.Equal(old, data) {
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}

	return atomicfile.Write(p, data, 0o644)
}

// renderedNote is the first line of rigger stack render: what it cannot
// know without a cluster.
const renderedNote = "# rendered without a cluster: node attributes, existing releases and server-side defaults are not known here"

// renderedStack is the output of rigger stack render after its first line.
type renderedStack struct {
	Stack      string                 `json:"stack"`
	Region     string                 `json:"region"`
	RegionFile string                 `json:"region_file,omitempty"`
	Releases   []renderedStackRelease `json:"releases"`
	Outputs    []rigger.Output        `json:"outputs"`
}

// renderedStackRelease is a release of rigger stack render.
type renderedStackRelease struct {
	Name      string             `json:"name"`
	Namespace string             `json:"namespace"`
	Part      string             `json:"part,omitempty"`
	Module    string             `json:"module,omitempty"`
	Version   string             `json:"version,omitempty"`
	Enabled   bool               `json:"enabled"`
	Resources []renderedResource `json:"resources"`
}

// renderStack packs the stack in the directory of the flags as it goes to
// the servers (Engine.Package), loads the package and evaluates it in the
// region of the flags without a cluster (Engine.RenderStack). It writes
// renderedNote, then the releases with their resources as JSON; the items
// of a secret are named, their values not shown.
func renderStack(ctx context.Context, logger *slog.Logger, stdout, stderr io.Writer, f *stackFlags) error {
	eng, err := offlineEngine(logger)
	if err != nil {
		return err
	}

	info, err := os.Stat(f.dir)
	if err != nil {
		return err
	}

	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", f.dir)
	}

	root, rel, err := moduleRoot(f.dir)
	if err != nil {
		return err
	}

	pkg, diags := eng.Package(ctx, os.DirFS(root), rel)
	if diags.HasErrors() {
		return reportDiags(stderr, f.dir, diags)
	}

	s, moreDiags := eng.LoadStackFiles(ctx, pkg.Archive)
	if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
		return reportDiags(stderr, f.dir, diags)
	}

	if named := s.NamedRegion(); named != "" && f.region != "" && f.region != named {
		return fmt.Errorf("the stack %s names the region %s; render it without --region or with --region %s", s.Name(), named, named)
	}

	values, moreDiags := readValues(&renderFlags{files: f.files, vars: f.vars}, s.FormSchema())
	if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
		return reportDiags(stderr, f.dir, diags)
	}

	out, moreDiags := eng.RenderStack(ctx, s, f.region, values)
	if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
		return reportDiags(stderr, f.dir, diags)
	}

	if err := writeWarnings(stderr, f.dir, diags); err != nil {
		return err
	}

	return writeRenderedStack(stdout, out)
}

// writeRenderedStack writes renderedNote and the rendered stack as JSON.
func writeRenderedStack(w io.Writer, r *rigger.StackRender) error {
	doc := renderedStack{
		Stack: r.Stack, Region: r.Region, RegionFile: r.RegionFile,
		Releases: make([]renderedStackRelease, 0, len(r.Releases)), Outputs: r.Outputs,
	}

	for _, rel := range r.Releases {
		out := renderedStackRelease{
			Name: rel.Name, Namespace: rel.Namespace, Part: rel.Part, Module: rel.Module, Version: rel.Version,
			Enabled: rel.Enabled, Resources: make([]renderedResource, 0, len(rel.Resources)),
		}

		for _, res := range rel.Resources {
			out.Resources = append(out.Resources, renderedResource{Resource: res, SecretItems: res.SecretItems()})
		}

		doc.Releases = append(doc.Releases, out)
	}

	if _, err := fmt.Fprintln(w, renderedNote); err != nil {
		return err
	}

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)

	return enc.Encode(doc)
}
