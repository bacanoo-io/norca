// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/bacanoo-io/norca/norca/api"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
)

// The commands of a cluster (clusterCommands) run on the servers: the stack
// commands and install send what they name, a stack in a directory packed
// with every source it uses (localStack), and the servers evaluate it; an
// apply or a destroy runs there as an operation whose log the command
// follows. A refusal of the servers comes with diagnostics that name the
// file, line and column of the package (serverFailed).

// errDetached is the result of a command that stopped following an
// operation that goes on.
var errDetached = errors.New("detached")

// errLostOperation is the result of a command whose reads of the log of an
// operation failed: the operation may run on, its result is not known.
var errLostOperation = errors.New("lost the operation")

// transient reports an error of a request that may pass when tried again:
// no answer, or an answer of 429 or 5xx.
func transient(err error) bool {
	var resp api.UnexpectedResponseError
	if !errors.As(err, &resp) || !resp.HasStatusCode() {
		return true
	}

	code := resp.StatusCode()

	return code == http.StatusTooManyRequests || code >= http.StatusInternalServerError
}

// valuesHCL writes values as a file of values: one attribute per variable,
// by name.
func valuesHCL(values rigger.Values) string {
	f := hclwrite.NewEmptyFile()
	body := f.Body()

	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}

	slices.Sort(names)

	for _, name := range names {
		body.SetAttributeValue(name, values[name].Value)
	}

	return string(f.Bytes())
}

// serverStack is a stack request of the flags: the files of a stack in a
// directory, or the source of a published one, with the values of the
// flags, and the client in its namespace of the region the stack names,
// else of --region or NORCA_REGION, else of none: the agent of NORCA_ADDR
// answers for its own region, whose servers then take the stack as theirs.
func serverStack(ctx context.Context, logger *slog.Logger, stderr io.Writer, f *stackFlags) (*api.Client, *api.RiggerStackRequest, error) {
	req := &api.RiggerStackRequest{Source: f.address, Version: f.version, Prune: f.prune, Adopt: f.adopt, PurgeSecrets: f.purgeSecrets}
	namespace, region := f.namespace, f.region

	// The variables of a published stack are known to the servers only: its
	// -var values are sent as readValues guesses them without a form.
	var form map[string]any

	if f.address == "" {
		s, pkg, err := localStack(ctx, logger, stderr, f)
		if err != nil {
			return nil, nil, err
		}

		req.Files = pkg.Archive

		namespace = s.Namespace()
		region = cmp.Or(s.NamedRegion(), region)
		form = s.FormSchema()
	}

	// The warnings too: of a variable of the environment that is not used.
	values, diags := readValues(&renderFlags{files: f.files, vars: f.vars}, form)
	if err := checkDiags(stderr, f.dir, diags); err != nil {
		return nil, nil, err
	}

	if len(values) > 0 {
		req.Values = valuesHCL(values)
	}

	client, err := newClient(region)
	if err != nil {
		return nil, nil, err
	}

	if namespace != "" {
		client.SetNamespace(namespace)
	}

	return client, req, nil
}

// localStack loads the stack in the directory of the flags, without a
// cluster, and packs it with every source it uses: the package is what is
// sent to the servers, which evaluate it and check every source it records.
func localStack(ctx context.Context, logger *slog.Logger, stderr io.Writer, f *stackFlags) (*rigger.Stack, *rigger.Package, error) {
	eng, err := offlineEngine(logger)
	if err != nil {
		return nil, nil, err
	}

	s, _, diags, err := loadStack(ctx, eng, f)
	if err != nil {
		return nil, nil, err
	}

	if diags.HasErrors() {
		return nil, nil, reportDiags(stderr, f.dir, diags)
	}

	pkg, diags := s.Package()
	if diags.HasErrors() {
		return nil, nil, reportDiags(stderr, f.dir, diags)
	}

	return s, pkg, nil
}

// serverFailed is the error of a request the servers refused: with the
// diagnostics they returned (an api.RiggerError, which the client of the
// API asks for), those are written for a person under the stack or module
// of dir, each with the file, line and column of the package it names, and
// the command ends (errReported); any other error is err.
func serverFailed(w io.Writer, dir string, err error) error {
	var refused *api.RiggerError
	if !errors.As(err, &refused) || len(refused.Diagnostics) == 0 {
		return err
	}

	if werr := writeServerDiags(w, dir, refused.Diagnostics); werr != nil {
		return werr
	}

	return errReported
}

// writeServerDiags writes diagnostics of the servers as writeDiags writes
// those of the engine here: under "In <dir>:", each "Error: " or "Warning: ",
// "<file>:<line>,<column>: " when it names a place, its summary and, after
// an empty line, its detail. A dir that is the address of a source is
// written without its credentials and query.
func writeServerDiags(w io.Writer, dir string, diags []api.RiggerDiagnostic) error {
	var b strings.Builder

	fmt.Fprintf(&b, "In %s:\n", redactAddress(dir))

	for _, d := range diags {
		severity := "Error"
		if d.Severity == "warning" {
			severity = "Warning"
		}

		fmt.Fprintf(&b, "%s: %s%s\n", severity, diagPlace(d), d.Summary)

		if detail := strings.TrimSpace(d.Detail); detail != "" {
			fmt.Fprintf(&b, "\n%s\n", detail)
		}

		b.WriteString("\n")
	}

	_, err := io.WriteString(w, b.String())

	return err
}

// diagPlace is where a diagnostic of the servers points, as a prefix of its
// summary: "<file>:<line>,<column>: ", without what it does not name.
func diagPlace(d api.RiggerDiagnostic) string {
	switch {
	case d.Filename == "":
		return ""
	case d.Line == 0:
		return d.Filename + ": "
	case d.Column == 0:
		return fmt.Sprintf("%s:%d: ", d.Filename, d.Line)
	default:
		return fmt.Sprintf("%s:%d,%d: ", d.Filename, d.Line, d.Column)
	}
}

// serverWarnings writes the warnings the servers return.
func serverWarnings(w io.Writer, warnings []string) {
	for _, s := range warnings {
		warn(w, "%s", s)
	}
}

// serverPlan plans a stack on the servers. A plan with changes exits with 2,
// one the servers would refuse a change of with 1.
func serverPlan(ctx context.Context, logger *slog.Logger, stdout, stderr io.Writer, f *stackFlags) error {
	client, req, err := serverStack(ctx, logger, stderr, f)
	if err != nil {
		return err
	}

	out, _, err := client.Rigger().StackPlan(req, (&api.WriteOptions{}).WithContext(ctx))
	if err != nil {
		return serverFailed(stderr, f.dir, err)
	}

	serverWarnings(stderr, out.Warnings)

	var plan rigger.StackPlan
	if err := convertJSON(out.Plan, &plan); err != nil {
		return err
	}

	if err := writePlan(stdout, &plan, f.json, f.prune); err != nil {
		return err
	}

	return planResult(&plan, f.prune)
}

// serverStatus reads the status of a stack on the servers.
func serverStatus(ctx context.Context, logger *slog.Logger, stdout, stderr io.Writer, f *stackFlags) error {
	client, req, err := serverStack(ctx, logger, stderr, f)
	if err != nil {
		return err
	}

	out, _, err := client.Rigger().StackStatus(req, (&api.WriteOptions{}).WithContext(ctx))
	if err != nil {
		return serverFailed(stderr, f.dir, err)
	}

	var status []rigger.ReleaseStatus
	if err := convertJSON(out.Releases, &status); err != nil {
		return err
	}

	return writeStatus(stdout, status, f.json)
}

// serverOperation starts an apply (or with destroy, a destroy) of a stack
// on the servers and follows it to its end.
func serverOperation(ctx context.Context, logger *slog.Logger, stdout, stderr io.Writer, f *stackFlags, destroy bool) error {
	client, req, err := serverStack(ctx, logger, stderr, f)
	if err != nil {
		return err
	}

	start := client.Rigger().StackApply
	if destroy {
		start = client.Rigger().StackDestroy
	}

	op, _, err := start(req, (&api.WriteOptions{}).WithContext(ctx))
	if err != nil {
		return serverFailed(stderr, f.dir, err)
	}

	if _, err := fmt.Fprintf(stderr, "operation %s of the stack %s in %s\n", op.Name, op.Spec.Stack, op.Namespace); err != nil {
		return err
	}

	// With --json the plan goes into the one document of the end (an
	// apply; destroy has no --json).
	asJSON := f.json && !destroy

	for _, r := range op.Status.Plan {
		if asJSON {
			break
		}

		if _, err := fmt.Fprintf(stdout, "  %s %s/%s\n", r.Action, r.Namespace, r.Release); err != nil {
			return err
		}
	}

	// What the servers said of the plan and the apply of each release.
	operationWarnings(stderr, op.Status.Plan)

	done, err := followOperationWith(ctx, logger, stderr, client, op.Namespace, op.Name, operationPollRetry)
	if err != nil {
		return err
	}

	operationWarnings(stderr, done.Status.Outcomes)

	if !asJSON {
		return writeOperation(stdout, done)
	}

	doc := appliedJSON{Operation: op.Name, Plan: operationOutcomes(op.Status.Plan), Outcomes: operationOutcomes(done.Status.Outcomes)}
	if err := writeAppliedJSON(stdout, doc); err != nil {
		return err
	}

	return operationErr(done)
}

// operationWarnings writes the warnings of the servers on the releases of
// an operation.
func operationWarnings(w io.Writer, releases []api.RiggerOperationRelease) {
	for _, r := range releases {
		for _, s := range r.Warnings {
			warn(w, "%s/%s: %s", r.Namespace, r.Release, s)
		}
	}
}

// operationOutcomes are the releases of an operation in the shape of the
// outcomes of an apply here.
func operationOutcomes(releases []api.RiggerOperationRelease) []rigger.ReleaseOutcome {
	out := make([]rigger.ReleaseOutcome, 0, len(releases))

	for _, r := range releases {
		out = append(out, rigger.ReleaseOutcome{
			Release: host.ReleaseRef{Namespace: r.Namespace, Name: r.Release},
			Action:  rigger.ReleaseAction(r.Action), Revision: r.Revision, Skipped: r.Skipped, Failed: r.Failed,
			Warnings: r.Warnings, Gate: r.Gate,
		})
	}

	return out
}

// operationLogWait is how long a read of the log of an operation waits for
// its next records.
const operationLogWait = 20 * time.Second

// pollRetry is how a read of the log of an operation that failed is tried
// again: after first, twice as long each time up to most, until the reads
// have failed for giveUp.
type pollRetry struct{ first, most, giveUp time.Duration }

// operationPollRetry outlasts an election of the leader and a restart of a
// proxy.
var operationPollRetry = pollRetry{first: 500 * time.Millisecond, most: 10 * time.Second, giveUp: 2 * time.Minute}

// failedReads are the reads of a log that failed in a row.
type failedReads struct {
	retry pollRetry
	since time.Time // of the first
	wait  time.Duration
}

// again reports whether the read that failed with err is tried again, after
// it has waited for its turn (or for ctx): a transient error, while the reads
// have failed for less than retry.giveUp.
func (r *failedReads) again(ctx context.Context, err error) bool {
	if r.since.IsZero() {
		r.since, r.wait = time.Now(), r.retry.first
	}

	if !transient(err) || time.Since(r.since) >= r.retry.giveUp {
		return false
	}

	timer := time.NewTimer(r.wait)
	defer timer.Stop()

	select {
	case <-ctx.Done():
	case <-timer.C:
	}

	r.wait = min(2*r.wait, r.retry.most)

	return true
}

// followOperation writes the log of an operation through the logger as it
// comes, then what it did. Done ctx (a Ctrl-C) asks the servers to cancel
// the operation, which stops before its next release, and goes on
// following; a second Ctrl-C detaches and leaves it running. A read that
// fails for a while (operationPollRetry) ends the command with the way to
// follow the operation again: it runs on.
func followOperation(ctx context.Context, logger *slog.Logger, stdout, stderr io.Writer, client *api.Client, namespace, name string) error {
	op, err := followOperationWith(ctx, logger, stderr, client, namespace, name, operationPollRetry)
	if err != nil {
		return err
	}

	return writeOperation(stdout, op)
}

// followOperationWith follows an operation as followOperation does, with
// the retry of a failed read, and returns the operation at its end.
func followOperationWith(ctx context.Context, logger *slog.Logger, stderr io.Writer, client *api.Client,
	namespace, name string, retry pollRetry,
) (*api.RiggerOperation, error) {
	follow, detach := context.WithCancel(context.Background())
	canceller := make(chan struct{})

	// The goroutine writes to stderr: it ends before the caller goes on.
	defer func() {
		detach()
		<-canceller
	}()

	go func() {
		defer close(canceller)

		cancelWhenDone(ctx, follow, detach, stderr, client, name)
	}()

	var (
		after uint64
		noLog sync.Once
		reads = failedReads{retry: retry}
	)

	for {
		page, _, err := client.Rigger().OperationLog(name, after, 0, operationLogWait, (&api.QueryOptions{}).WithContext(follow))
		if err != nil {
			if follow.Err() != nil {
				warn(stderr, "left the operation %s running: norca rigger operation follow %s --namespace %s", name, name, namespace)

				return nil, errDetached
			}

			if !reads.again(follow, err) {
				warn(stderr, "the operation %s may still run: norca rigger operation follow %s --namespace %s", name, name, namespace)

				return nil, fmt.Errorf("%w %s: %w", errLostOperation, name, err)
			}

			continue
		}

		reads = failedReads{retry: retry}

		if page.LogUnavailable != "" {
			noLog.Do(func() {
				warn(stderr, "the log of the operation %s can't be read (%s): following its phase", name, page.LogUnavailable)
			})
		}

		for _, line := range page.Lines {
			logLine(follow, logger, line.Line)
			after = line.Seq
		}

		if page.Finished {
			break
		}
	}

	// With follow, as the requests before: the second interrupt ends this
	// one too.
	op, _, err := client.Rigger().Operation(name, queryOptions(follow))

	return op, err
}

// cancelWhenDone asks the servers to cancel the operation when ctx is done
// (a Ctrl-C), and detaches at a second Ctrl-C. It returns when follow is
// done.
func cancelWhenDone(ctx, follow context.Context, detach context.CancelFunc, stderr io.Writer, client *api.Client, name string) {
	select {
	case <-follow.Done():
		return
	case <-ctx.Done():
	}

	warn(stderr, "cancelling the operation %s: it stops before its next release; Ctrl-C again to leave it running", name)

	// The first Ctrl-C cancelled ctx; the second comes here.
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)

	defer signal.Stop(interrupt)

	// Done follow ended the request itself: the operation is over, or the
	// command left it running and said so.
	_, _, err := client.Rigger().CancelOperation(name, (&api.WriteOptions{}).WithContext(follow))
	if err != nil && follow.Err() == nil {
		warn(stderr, "the operation %s could not be cancelled: %v", name, err)
	}

	select {
	case <-follow.Done():
	case <-interrupt:
		detach()
	}
}

// logLine writes a record of the log of an operation through logger, as
// the records of a command run here are written.
func logLine(ctx context.Context, logger *slog.Logger, line map[string]any) {
	level := slog.LevelInfo
	if s, ok := line[slog.LevelKey].(string); ok {
		_ = level.UnmarshalText([]byte(s))
	}

	if !logger.Enabled(ctx, level) {
		return
	}

	at := time.Now()

	if s, ok := line[slog.TimeKey].(string); ok {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			at = t
		}
	}

	msg, _ := line[slog.MessageKey].(string)
	r := slog.NewRecord(at, level, msg, 0)

	keys := make([]string, 0, len(line))
	for k := range line {
		if k != slog.LevelKey && k != slog.TimeKey && k != slog.MessageKey {
			keys = append(keys, k)
		}
	}

	slices.Sort(keys)

	for _, k := range keys {
		r.AddAttrs(logAttr(k, line[k]))
	}

	_ = logger.Handler().Handle(ctx, r)
}

// logAttr is an attribute of a record of the log of an operation: a whole
// number of JSON is an integer again (the depth of an operation, a
// revision), for the handlers that read it as one.
func logAttr(key string, v any) slog.Attr {
	if f, ok := v.(float64); ok && f == math.Trunc(f) && math.Abs(f) < 1<<53 {
		return slog.Int64(key, int64(f))
	}

	return slog.Any(key, v)
}

// writeOperation writes what an operation did, each release with the
// approval gate its apply ended at, and returns its error when it did not
// succeed.
func writeOperation(w io.Writer, op *api.RiggerOperation) error {
	for _, o := range op.Status.Outcomes {
		if o.Action == string(rigger.ActionUnchanged) || o.Action == string(rigger.ActionDisabled) {
			continue
		}

		line := outcomeLine(o.Action, o.Namespace, o.Release, o.Revision, o.Skipped, o.Failed)
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}

		if err := writeGate(w, o.Gate); err != nil {
			return err
		}
	}

	return operationErr(op)
}

// writeGate writes that an apply ended at the approval gate of a job: the
// release is applied, and its deployments wait for an operator's approval
// (norca deployment run); nothing when no gate held it.
func writeGate(w io.Writer, gate string) error {
	if gate == "" {
		return nil
	}

	_, err := fmt.Fprintf(w, "  approval gate: %s\n", gate)

	return err
}

// operationErr is the error of an operation that did not succeed.
func operationErr(op *api.RiggerOperation) error {
	switch op.Status.Phase {
	case "Succeeded":
		return nil
	case "Cancelled":
		return fmt.Errorf("the operation %s was cancelled", op.Name)
	default:
		return fmt.Errorf("the operation %s is %s: %s", op.Name, op.Status.Phase, op.Status.Error)
	}
}

// serverInstall installs one release of a module through the servers: the
// module in a directory, sent as files, or one the servers fetch from a
// registry they synced or have built in.
func serverInstall(ctx context.Context, logger *slog.Logger, stdout, stderr io.Writer, f *installFlags) error {
	var (
		req    *api.RiggerInstallRequest
		values rigger.Values
		err    error
	)

	if f.address == "" {
		req, values, err = serverInstallFiles(ctx, logger, stderr, f)
	} else {
		req, values, err = serverInstallFetched(stderr, f)
	}

	if err != nil {
		return err
	}

	if len(values) > 0 {
		req.Values = valuesHCL(values)
	}

	client, err := newClient(f.region)
	if err != nil {
		return err
	}

	client.SetNamespace(f.namespace)

	out, _, err := client.Rigger().Install(req, false, (&api.WriteOptions{}).WithContext(ctx))
	if err != nil {
		return serverFailed(stderr, f.target(), err)
	}

	serverWarnings(stderr, out.Warnings)

	return writeInstalled(stdout, f.namespace+"/"+f.name, out)
}

// writeInstalled writes what an install of the release did: its action and
// revision, the approval gate its deployments wait at, and the next steps
// of its module.
func writeInstalled(w io.Writer, release string, out *api.RiggerInstallResponse) error {
	if out.Action == string(rigger.ActionUnchanged) {
		_, err := fmt.Fprintf(w, "%s is unchanged (revision %d)\n", release, out.Revision)

		return err
	}

	if _, err := fmt.Fprintf(w, "%s %s: revision %d\n", out.Action, release, out.Revision); err != nil {
		return err
	}

	if err := writeGate(w, out.Gate); err != nil {
		return err
	}

	return writeNextSteps(w, out.NextSteps)
}

// serverInstallFiles is the request of an install of the module in a
// directory, sent as files, and the values of the flags.
func serverInstallFiles(ctx context.Context, logger *slog.Logger, stderr io.Writer, f *installFlags) (*api.RiggerInstallRequest, rigger.Values, error) {
	eng, err := offlineEngine(logger)
	if err != nil {
		return nil, nil, err
	}

	m, diags, err := loadModule(ctx, eng, f.dir)
	if err != nil {
		return nil, nil, err
	}

	if diags.HasErrors() {
		return nil, nil, reportDiags(stderr, f.dir, diags)
	}

	// The warnings too: of a variable of the environment that is not used.
	values, diags := readValues(&f.renderFlags, m.FormSchema())
	if err := checkDiags(stderr, f.dir, diags); err != nil {
		return nil, nil, err
	}

	files, err := m.Archive()
	if err != nil {
		return nil, nil, err
	}

	return &api.RiggerInstallRequest{
		Release: f.name, Files: files, Adopt: f.adopt, PurgeSecrets: f.purgeSecrets, Timeout: f.timeout,
	}, values, nil
}

// serverInstallFetched is the request of an install of a module the
// servers fetch (moduleInstallRequest), and the values of the flags: read
// without the variables of the module, which only the servers load, so a
// -var is typed as it is written and the environment gives none.
func serverInstallFetched(stderr io.Writer, f *installFlags) (*api.RiggerInstallRequest, rigger.Values, error) {
	req, err := moduleInstallRequest(f)
	if err != nil {
		return nil, nil, err
	}

	values, diags := readValues(&f.renderFlags, nil)
	if err := checkDiags(stderr, f.address, diags); err != nil {
		return nil, nil, err
	}

	return req, values, nil
}

// serverImportBundle sends a bundle to the servers, which check it and keep
// it for the whole cluster.
func serverImportBundle(ctx context.Context, w io.Writer, p string) error {
	data, err := os.ReadFile(filepath.Clean(p))
	if err != nil {
		return err
	}

	client, err := newClient("")
	if err != nil {
		return err
	}

	b, _, err := client.Rigger().ImportBundle(data, (&api.WriteOptions{}).WithContext(ctx))
	if err != nil {
		return err
	}

	for _, m := range b.Modules {
		if _, err := fmt.Fprintf(w, "imported %s\n", m); err != nil {
			return err
		}
	}

	_, err = fmt.Fprintf(w, "the cluster keeps the bundle as %s\n", b.Name)

	return err
}

// convertJSON copies from into to through JSON: a type of the API into the
// type of the library it was written from.
func convertJSON(from, to any) error {
	data, err := json.Marshal(from)
	if err != nil {
		return err
	}

	return json.Unmarshal(data, to)
}

// outcomeLine is the line of a release of an apply: what was to be done to
// it, and whether it was done, failed or skipped. The revision is named for
// a release that was applied.
func outcomeLine(action, namespace, release string, revision uint64, skipped, failed bool) string {
	switch {
	case failed:
		return fmt.Sprintf("%s %s/%s: failed", action, namespace, release)
	case skipped:
		return fmt.Sprintf("%s %s/%s: skipped", action, namespace, release)
	case revision == 0: // a release that was removed
		return fmt.Sprintf("%s %s/%s: done", action, namespace, release)
	}

	return fmt.Sprintf("%s %s/%s: done (revision %d)", action, namespace, release, revision)
}
