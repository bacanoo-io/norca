// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/norca/api"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
)

// The paths of the operation op1 the fakes of the servers answer.
const (
	opLogPath    = "/v1/rigger/operation/op1/log"
	opObjectPath = "/v1/object/rigger.norca.io/Operation/op1"
	// cart is the namespace and the stack of the tests of an operation that
	// read no answer of the servers with them.
	cart = "cart"
)

// The values of the flags reach the servers as a file of values that reads
// back to the same values.
func TestValuesHCL(t *testing.T) {
	t.Parallel()

	values := rigger.Values{
		"count": {Value: cty.NumberIntVal(3)},
		"name":  {Value: cty.StringVal("web \"one\"")},
		"tags":  {Value: cty.TupleVal([]cty.Value{cty.StringVal("a"), cty.StringVal("b")})},
		"on":    {Value: cty.True},
	}

	src := valuesHCL(values)

	got, diags := rigger.ParseValues("values.vars.hcl", []byte(src))
	if diags.HasErrors() {
		t.Fatalf("%s: %v", src, diags)
	}

	if len(got) != len(values) {
		t.Fatalf("read %d values of %s", len(got), src)
	}

	for name, v := range values {
		if !got[name].Value.RawEquals(v.Value) {
			t.Errorf("%s = %#v, want %#v", name, got[name].Value, v.Value)
		}
	}

	if strings.Index(src, "count") > strings.Index(src, "tags") {
		t.Errorf("the values are not in the order of their names:\n%s", src)
	}
}

// A record of the log of an operation is written through the logger of the
// command, at its level, with its time, message and attributes.
func TestLogLine(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx := context.Background()

	logLine(ctx, logger, map[string]any{"time": "2026-11-22T10:00:00Z", "level": "DEBUG", "msg": "hidden"})
	logLine(ctx, logger, map[string]any{
		"time": "2026-11-22T10:00:01.5Z", "level": "WARN", "msg": "release.apply", "release": "front", "revision": float64(2),
	})

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("wrote %q, want the warning only", buf.String())
	}

	var got map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatal(err)
	}

	if got["msg"] != "release.apply" || got["level"] != "WARN" || got["release"] != "front" || got["time"] != "2026-11-22T10:00:01.5Z" {
		t.Errorf("wrote %v", got)
	}

	// The tree a person reads takes the depth of an operation as an integer.
	var tree bytes.Buffer

	logger, err := newLogger(&tree, "text", "info")
	if err != nil {
		t.Fatal(err)
	}

	logLine(ctx, logger, map[string]any{
		"time": "2026-11-22T10:00:01Z", "level": "INFO", "msg": "release.apply started",
		"op": "a1", "depth": float64(1), "duration": "1.5ms", "revision": float64(2),
	})

	if !strings.Contains(tree.String(), "release.apply started") || !strings.Contains(tree.String(), "revision=2") {
		t.Errorf("wrote %q", tree.String())
	}
}

// What an operation did is written; one that did not succeed is an error
// with its phase and error.
func TestWriteOperation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		phase   string
		errText string
		wantErr string
	}{
		{name: "succeeded", phase: "Succeeded"},
		{name: "failed", phase: "Failed", errText: "release web: timeout", wantErr: "is Failed: release web: timeout"},
		{name: "cancelled", phase: "Cancelled", wantErr: "was cancelled"},
		{name: "interrupted", phase: "Interrupted", errText: "the leader changed", wantErr: "is Interrupted"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			const ns = "shop"

			op := &api.RiggerOperation{Name: "shop-apply-1", Status: api.RiggerOperationStatus{
				Phase: tt.phase, Error: tt.errText,
				Outcomes: []api.RiggerOperationRelease{
					{Namespace: ns, Release: "db", Action: "install", Revision: 1},
					{Namespace: ns, Release: "cache", Action: "unchanged", Revision: 4},
					{Namespace: ns, Release: "api", Action: "install", Failed: true},
					{Namespace: ns, Release: "web", Action: "upgrade", Skipped: true},
				},
			}}

			var buf bytes.Buffer

			err := writeOperation(&buf, op)

			want := "install shop/db: done (revision 1)\ninstall shop/api: failed\nupgrade shop/web: skipped\n"
			if buf.String() != want {
				t.Errorf("wrote %q, want %q", buf.String(), want)
			}

			switch {
			case tt.wantErr == "" && err != nil:
				t.Errorf("writeOperation() = %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Errorf("writeOperation() = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

// -server is refused on the commands the servers don't run, and
// RIGGER_SERVER turns it on.
func TestServerFlag(t *testing.T) {
	for _, args := range [][]string{
		{cmdStack, "validate", "-server"},
		{cmdStack, "sync", "-server"},
		{"bundle", "create", "-server", "-o", "x.riggerbundle"},
	} {
		var stderr bytes.Buffer
		if code := Run(context.Background(), args, &bytes.Buffer{}, &stderr); code != exitError || !strings.Contains(stderr.String(), "-server works with") {
			t.Errorf("%v: exit %d, %q", args, code, stderr.String())
		}
	}

	if serverDefault() {
		t.Fatal("the server mode is on without RIGGER_SERVER")
	}

	t.Setenv(serverEnv, "1")

	if !serverDefault() {
		t.Error("RIGGER_SERVER=1 does not turn the server mode on")
	}

	// The variable turns it on where it works: the local commands stay.
	for _, args := range [][]string{
		{cmdStack, "validate", t.TempDir()},
		{cmdStack, "sync", t.TempDir()},
		{cmdStack, "publish", t.TempDir()},
		{"bundle", "create", t.TempDir()},
		{"bundle", "inspect", t.TempDir()},
	} {
		var stderr bytes.Buffer

		Run(t.Context(), args, &bytes.Buffer{}, &stderr)

		if strings.Contains(stderr.String(), "-server works with") {
			t.Errorf("%v with %s=1: %q", args, serverEnv, stderr.String())
		}
	}
}

// A done context while the command follows an operation (a Ctrl-C) asks
// the servers to cancel it, and the command follows it to its end.
func TestFollowOperation_Cancel(t *testing.T) {
	t.Parallel()

	var cancelled atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/v1/rigger/operation/op1/cancel":
			cancelled.Store(true)

			_, _ = w.Write([]byte(`{"name":"op1","status":{"phase":"Running","cancelRequested":true}}`))
		case r.URL.Path == opLogPath:
			if !cancelled.Load() {
				_, _ = w.Write([]byte(`{"Lines":[],"Phase":"Running","Finished":false}`))

				return
			}

			_, _ = w.Write([]byte(`{"Lines":[{"Seq":1,"Line":{"level":"INFO","msg":"stack.apply stopped"}}],"Phase":"Cancelled","Finished":true}`))
		case r.URL.Path == opObjectPath:
			_, _ = w.Write([]byte(`{"Namespace":"shop","Name":"op1","Spec":{"stack":"shop","action":"apply"},` +
				`"Status":{"phase":"Cancelled","outcomes":[{"namespace":"shop","release":"db","action":"install","revision":1}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := api.DefaultConfig()
	cfg.Address = srv.URL

	client, err := api.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var stdout, stderr, logs bytes.Buffer

	logger := slog.New(slog.NewTextHandler(&logs, nil))

	err = followOperation(ctx, logger, &stdout, &stderr, client, "shop", "op1")
	if err == nil || !strings.Contains(err.Error(), "was cancelled") {
		t.Errorf("followOperation() = %v", err)
	}

	if !cancelled.Load() {
		t.Error("the operation was not cancelled")
	}

	if !strings.Contains(logs.String(), "stack.apply stopped") || stdout.String() != "install shop/db: done (revision 1)\n" {
		t.Errorf("log %q, out %q", logs.String(), stdout.String())
	}

	if !strings.Contains(stderr.String(), "cancelling the operation op1") {
		t.Errorf("stderr %q", stderr.String())
	}
}

// Where the log can't be read the command follows the phase, says so once
// and has the result of the operation.
func TestFollowOperation_WithoutLog(t *testing.T) {
	t.Parallel()

	var reads atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case opLogPath:
			phase, finished := "Running", "false"
			if reads.Add(1) > 2 {
				phase, finished = "Succeeded", "true"
			}

			_, _ = w.Write([]byte(`{"Lines":[],"Phase":"` + phase + `","Finished":` + finished + `,"LogUnavailable":"the bus is not ready"}`))
		case opObjectPath:
			_, _ = w.Write([]byte(`{"Namespace":"shop","Name":"op1","Spec":{"stack":"shop","action":"apply"},"Status":{"phase":"Succeeded"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := api.DefaultConfig()
	cfg.Address = srv.URL

	client, err := api.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer

	if err := followOperation(t.Context(), slog.New(slog.DiscardHandler), &stdout, &stderr, client, "shop", "op1"); err != nil {
		t.Errorf("followOperation() = %v", err)
	}

	if strings.Count(stderr.String(), "the bus is not ready") != 1 {
		t.Errorf("stderr %q, want the reason once", stderr.String())
	}
}

// operationServer serves the operation op1 of the namespace shop, which
// succeeds; logStatus answers a read of its log with a status of its own
// (0 for the log).
func operationServer(t *testing.T, logStatus func() int) *api.Client {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case opLogPath:
			if code := logStatus(); code != 0 {
				http.Error(w, http.StatusText(code), code)

				return
			}

			_, _ = w.Write([]byte(`{"Lines":[{"Seq":1,"Line":{"level":"INFO","msg":"stack.apply"}}],"Phase":"Succeeded","Finished":true}`))
		case opObjectPath:
			_, _ = w.Write([]byte(`{"Namespace":"shop","Name":"op1","Spec":{"stack":"shop","action":"apply"},"Status":{"phase":"Succeeded"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	cfg := api.DefaultConfig()
	cfg.Address = srv.URL

	client, err := api.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	return client
}

// A read of the log that fails while the operation runs on (an election of
// the leader, a 5xx of a proxy) is tried again, and the command follows the
// operation to its end (review 2026-11-28 R27).
func TestFollowOperation_RetriesFailedRead(t *testing.T) {
	t.Parallel()

	var reads atomic.Int32

	client := operationServer(t, func() int {
		if reads.Add(1) <= 2 {
			return http.StatusServiceUnavailable
		}

		return 0
	})

	var stderr bytes.Buffer

	retry := pollRetry{first: time.Millisecond, most: 2 * time.Millisecond, giveUp: time.Minute}
	if _, err := followOperationWith(t.Context(), slog.New(slog.DiscardHandler), &stderr, client, cart, "op1", retry); err != nil {
		t.Fatalf("followOperation() = %v\nstderr:\n%s", err, stderr.String())
	}

	if reads.Load() != 3 {
		t.Errorf("the log was read %d times, want 3", reads.Load())
	}
}

// A read that keeps failing ends the command with the way to follow the
// operation again; a refusal (404, 403) is not tried again.
func TestFollowOperation_GivesUp(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		status   int
		expected int32
	}{
		{name: "unavailable", status: http.StatusBadGateway, expected: 0},
		{name: "not found", status: http.StatusNotFound, expected: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var reads atomic.Int32

			client := operationServer(t, func() int {
				reads.Add(1)

				return tt.status
			})

			var stderr bytes.Buffer

			retry := pollRetry{first: time.Millisecond, most: 2 * time.Millisecond, giveUp: 50 * time.Millisecond}

			_, err := followOperationWith(t.Context(), slog.New(slog.DiscardHandler), &stderr, client, cart, "op1", retry)
			if err == nil || !strings.Contains(stderr.String(), "rigger operation follow op1 --namespace cart") {
				t.Errorf("followOperation() = %v, stderr %q; want an error and the way to follow it again", err, stderr.String())
			}

			if tt.expected != 0 && reads.Load() != tt.expected {
				t.Errorf("the log was read %d times, want %d", reads.Load(), tt.expected)
			}

			if tt.expected == 0 && reads.Load() < 2 {
				t.Errorf("the log was read %d times, want it tried again", reads.Load())
			}
		})
	}
}

// stack apply --server --json writes one JSON document: the operation, its
// plan and what it did (review 2026-11-28 R71).
func TestServerOperation_JSON(t *testing.T) {
	t.Setenv("NORCA_ADDR", applyServer(t))
	t.Setenv("NORCA_NAMESPACE", "")

	var stdout, stderr bytes.Buffer

	f := &stackFlags{address: "acme/shop", json: true}
	if err := serverOperation(t.Context(), slog.New(slog.DiscardHandler), &stdout, &stderr, f, false); err != nil {
		t.Fatalf("serverOperation() = %v\nstderr:\n%s", err, stderr.String())
	}

	var got struct {
		Operation string                  `json:"operation"`
		Plan      []rigger.ReleaseOutcome `json:"plan"`
		Outcomes  []rigger.ReleaseOutcome `json:"outcomes"`
	}

	dec := json.NewDecoder(&stdout)
	if err := dec.Decode(&got); err != nil || dec.More() {
		t.Fatalf("stdout is not one JSON document (%v): %s", err, stdout.String())
	}

	if got.Operation != "op1" || len(got.Plan) != 1 || len(got.Outcomes) != 1 || got.Outcomes[0].Revision != 1 ||
		got.Outcomes[0].Release.Name != "db" {
		t.Errorf("the document %+v", got)
	}

	// The warnings of the servers (review of fix/rigger-review-2026-12-01,
	// item B4).
	if len(got.Plan) == 1 && len(got.Outcomes) == 1 &&
		(!slices.Equal(got.Plan[0].Warnings, []string{planWarning}) || !slices.Equal(got.Outcomes[0].Warnings, []string{applyWarning})) {
		t.Errorf("the warnings of the plan %q and of the apply %q", got.Plan[0].Warnings, got.Outcomes[0].Warnings)
	}
}

// The warnings of the servers on the plan and the apply of a release of an
// operation, as text (review of fix/rigger-review-2026-12-01, item B4).
func TestServerOperation_Warnings(t *testing.T) {
	t.Setenv("NORCA_ADDR", applyServer(t))
	t.Setenv("NORCA_NAMESPACE", "")

	var stdout, stderr bytes.Buffer

	f := &stackFlags{address: "acme/shop"}
	if err := serverOperation(t.Context(), slog.New(slog.DiscardHandler), &stdout, &stderr, f, false); err != nil {
		t.Fatalf("serverOperation() = %v\nstderr:\n%s", err, stderr.String())
	}

	for _, want := range []string{"shop/db: " + planWarning, "shop/db: " + applyWarning} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("the warnings do not say %q:\n%s", want, stderr.String())
		}
	}
}

// The warnings of the servers of applyServer.
const (
	planWarning  = `the namespace "later" of the release does not exist yet`
	applyWarning = "job db: placed on one node"
)

// applyServer serves an operation op1 that installs the release
// shop/db with warnings; it returns its address.
func applyServer(t *testing.T) string {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/v1/rigger/stack/apply":
			_, _ = w.Write([]byte(`{"Namespace":"shop","Name":"op1","Spec":{"stack":"shop","action":"apply"},` +
				`"Status":{"phase":"Running","plan":[{"namespace":"shop","release":"db","action":"install","warnings":[` +
				strconv.Quote(planWarning) + `]}]}}`))
		case opLogPath:
			_, _ = w.Write([]byte(`{"Lines":[],"Phase":"Succeeded","Finished":true}`))
		case opObjectPath:
			_, _ = w.Write([]byte(`{"Namespace":"shop","Name":"op1","Spec":{"stack":"shop","action":"apply"},` +
				`"Status":{"phase":"Succeeded","outcomes":[{"namespace":"shop","release":"db","action":"install","revision":1,` +
				`"warnings":[` + strconv.Quote(applyWarning) + `]}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	return srv.URL
}

// The outcomes of a local apply with --json are one JSON document with the
// plan (review 2026-11-28 R71).
func TestWriteApplied_JSON(t *testing.T) {
	t.Parallel()

	plan := &rigger.StackPlan{Stack: cart, Region: "eu"}
	outcomes := []rigger.ReleaseOutcome{{Release: host.ReleaseRef{Namespace: cart, Name: "db"}, Action: rigger.ActionInstall, Revision: 1}}

	var out bytes.Buffer

	if err := writeApplied(&out, plan, outcomes); err != nil {
		t.Fatal(err)
	}

	var got struct {
		Plan     rigger.StackPlan        `json:"plan"`
		Outcomes []rigger.ReleaseOutcome `json:"outcomes"`
	}

	dec := json.NewDecoder(&out)
	if err := dec.Decode(&got); err != nil || dec.More() {
		t.Fatalf("not one JSON document (%v): %s", err, out.String())
	}

	if got.Plan.Stack != cart || len(got.Outcomes) != 1 || got.Outcomes[0].Revision != 1 {
		t.Errorf("the document %+v", got)
	}
}

// A destroy reports its releases in the words of an apply, here and on the
// servers: "remove <namespace>/<name>: done", without a revision it has
// not (review 2026-11-28 R71).
func TestOutcomeLine_Remove(t *testing.T) {
	t.Parallel()

	if got := outcomeLine(string(rigger.ActionRemove), cart, "db", 0, false, false); got != "remove cart/db: done" {
		t.Errorf("outcomeLine() = %q", got)
	}

	if got := destroyedLine(host.ReleaseRef{Namespace: cart, Name: "db"}); got != "remove cart/db: done" {
		t.Errorf("destroyedLine() = %q", got)
	}
}
