// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package secretstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/secretstore/ubix/export/audit"
	"github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/shoenig/test/must"
)

func TestAuditFile_Records(t *testing.T) {
	ci.Parallel(t)
	path := filepath.Join(t.TempDir(), "audit.log")
	f, err := NewAuditFile(AuditFileConfig{Path: path}, testlog.HCLogger(t))
	must.NoError(t, err)
	broker := audit.NewBroker(f)

	rec := &structs.SecretAccessEvent{
		Region: "global", Server: "s1", Namespace: "prod", Path: "db", Version: 3,
		Operation: structs.SecretOpRead, Result: structs.SecretAccessResultOK,
		Accessor: &structs.SecretAccessor{JobID: "web", AllocationID: "a1", NodeID: "n1"},
	}
	ctx := WithAuditRecord(context.Background(), rec)
	must.NoError(t, broker.LogRequest(ctx, &audit.Entry{Operation: "read", Path: "prod/db"}))
	must.NoError(t, broker.LogResponse(ctx, &audit.Entry{Operation: "read", Path: "prod/db"}))
	// Without a Norca record the uBixVault entry is written.
	must.NoError(t, broker.LogResponse(context.Background(), &audit.Entry{Operation: "list", Path: "x"}))
	must.NoError(t, broker.Close())

	data, err := os.ReadFile(path)
	must.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	must.Len(t, 3, lines)
	var req, resp, plain map[string]any
	must.NoError(t, json.Unmarshal([]byte(lines[0]), &req))
	must.NoError(t, json.Unmarshal([]byte(lines[1]), &resp))
	must.NoError(t, json.Unmarshal([]byte(lines[2]), &plain))
	must.Eq(t, "request", req["type"])
	must.Nil(t, req["result"])
	must.Eq(t, "response", resp["type"])
	must.Eq(t, "ok", resp["result"])
	must.Eq(t, "prod", resp["namespace"])
	must.Eq(t, any(float64(3)), resp["version"])
	must.Eq(t, "web", resp["accessor"].(map[string]any)["JobID"])
	must.Eq(t, "x", plain["path"])

	info, err := os.Stat(path)
	must.NoError(t, err)
	if os.PathSeparator == '/' {
		must.Eq(t, os.FileMode(0o600), info.Mode().Perm())
	}

	// Closed devices refuse records: the broker is fail closed.
	must.Error(t, f.Log(ctx, &audit.Entry{Type: "response"}))
}

func TestAuditFile_Rotation(t *testing.T) {
	ci.Parallel(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.log")
	f, err := NewAuditFile(AuditFileConfig{Path: path, RotateBytes: 300, RotateMaxFiles: 2}, testlog.HCLogger(t))
	must.NoError(t, err)
	defer f.Close()
	now := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	f.now = func() time.Time { now = now.Add(time.Second); return now }

	rec := &structs.SecretAccessEvent{Namespace: "default", Path: strings.Repeat("p", 100), Operation: "read"}
	ctx := WithAuditRecord(context.Background(), rec)
	for i := 0; i < 10; i++ {
		must.NoError(t, f.Log(ctx, &audit.Entry{Type: "response", Time: now}))
	}
	rotated := f.Rotated()
	must.Len(t, 2, rotated)
	for _, p := range append(rotated, path) {
		info, err := os.Stat(p)
		must.NoError(t, err)
		must.LessEq(t, 300, info.Size())
	}

	// Time based rotation.
	path2 := filepath.Join(dir, "timed.log")
	g, err := NewAuditFile(AuditFileConfig{Path: path2, RotateDuration: time.Hour}, testlog.HCLogger(t))
	must.NoError(t, err)
	defer g.Close()
	clock := now
	g.now = func() time.Time { return clock }
	g.opened = clock
	must.NoError(t, g.Log(ctx, &audit.Entry{Type: "response", Time: clock}))
	clock = clock.Add(2 * time.Hour)
	must.NoError(t, g.Log(ctx, &audit.Entry{Type: "response", Time: clock}))
	must.Len(t, 1, g.Rotated())
}

// Only the files that the device has rotated itself count, and are deleted.
func TestAuditFile_FilesOfOthers(t *testing.T) {
	ci.Parallel(t)
	path := filepath.Join(t.TempDir(), "audit.log")
	others := []string{path + ".1.gz", path + ".20260101T000000.000000000Z.gz", path + ".README"}
	for _, name := range others {
		must.NoError(t, os.WriteFile(name, []byte("archive"), 0o600))
	}
	d, err := NewAuditFile(AuditFileConfig{Path: path, RotateBytes: 1, RotateMaxFiles: 2}, testlog.HCLogger(t))
	must.NoError(t, err)
	defer d.Close()
	clock := time.Now()
	d.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	for range 5 {
		must.NoError(t, d.Log(t.Context(), &audit.Entry{Type: "request", Time: clock}))
	}
	must.Len(t, 2, d.Rotated())
	for _, name := range others {
		must.FileExists(t, name)
	}
}

// A server that starts more often than the file is rotated by age.
func TestAuditFile_AgeAfterRestart(t *testing.T) {
	ci.Parallel(t)
	before := time.Now().Add(-25 * time.Hour)
	for _, tc := range []struct {
		name    string
		content string
		rotated int
	}{
		{"old", `{"time":"` + before.Format(time.RFC3339Nano) + `"}` + "\n", 1},
		{"young", `{"time":"` + time.Now().Add(-23*time.Hour).Format(time.RFC3339Nano) + `"}` + "\n", 0},
		{"no time in it: that of the file", "other\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := AuditFileConfig{Path: filepath.Join(t.TempDir(), "audit.log"), RotateDuration: 24 * time.Hour}
			must.NoError(t, os.WriteFile(cfg.Path, []byte(tc.content), 0o600))
			must.NoError(t, os.Chtimes(cfg.Path, before, before))
			d, err := NewAuditFile(cfg, testlog.HCLogger(t))
			must.NoError(t, err)
			defer d.Close()
			must.NoError(t, d.Log(t.Context(), &audit.Entry{Type: "request", Time: time.Now()}))
			must.Len(t, tc.rotated, d.Rotated())
		})
	}
}

// auditRig is an audit file that wants to rotate at every record, with a clock
// and a rename that the test controls.
type auditRig struct {
	*AuditFile
	t       *testing.T
	path    string
	clock   time.Time
	written int
	log     bytes.Buffer

	// renames counts the calls; renameHook replaces os.Rename if set.
	renames    int
	renameHook func(from, to string) error
}

func newAuditRig(t *testing.T) *auditRig {
	r := &auditRig{t: t, clock: time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)}
	r.path = filepath.Join(t.TempDir(), "audit.log")
	logger := hclog.New(&hclog.LoggerOptions{Output: &r.log, Level: hclog.Trace})
	f, err := NewAuditFile(AuditFileConfig{Path: r.path, RotateBytes: 1}, logger)
	must.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	f.now = func() time.Time { return r.clock }
	f.rename = func(from, to string) error {
		r.renames++
		if r.renameHook != nil {
			return r.renameHook(from, to)
		}
		return os.Rename(from, to)
	}
	r.AuditFile = f
	return r
}

// record logs one record. Its path carries a number, which records reads back.
func (r *auditRig) record() error {
	err := r.Log(context.Background(), &audit.Entry{
		Type: "request", Time: r.clock, Path: fmt.Sprintf("p%d", r.written)})
	if err == nil {
		r.written++
	}
	return err
}

// requireAll asserts that every accepted record is in one of the files, once
// and in order.
func (r *auditRig) requireAll() {
	r.t.Helper()
	var got, want []string
	for _, p := range append(r.Rotated(), r.path) {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var rec auditLine
			must.NoError(r.t, json.Unmarshal([]byte(line), &rec))
			got = append(got, rec.Path)
		}
	}
	for i := range r.written {
		want = append(want, fmt.Sprintf("p%d", i))
	}
	must.Eq(r.t, want, got)
}

func (r *auditRig) warnings() int { return strings.Count(r.log.String(), "[WARN]") }

func TestAuditFile_RenameFails(t *testing.T) {
	ci.Parallel(t)
	r := newAuditRig(t)
	r.renameHook = func(string, string) error { return errors.New("no rename today") }

	// The records go on into the current file for two minutes
	for range 120 {
		must.NoError(t, r.record())
		r.clock = r.clock.Add(time.Second)
	}
	must.Len(t, 0, r.Rotated())
	r.requireAll()

	// The rotation is tried again after a pause, not at each record, and the
	// log of the server says it about once a minute
	must.Between(t, 4, r.renames, 30)
	must.Between(t, 2, r.warnings(), 3)
	must.StrContains(t, r.log.String(), "no rename today")

	// It works again: the next try rotates
	r.renameHook = nil
	r.clock = r.clock.Add(auditRotateRetry)
	must.NoError(t, r.record())
	must.Len(t, 1, r.Rotated())
	r.requireAll()
}

// A rotation by age that fails is tried again after the same short pause, not
// after another whole period.
func TestAuditFile_RenameFails_ByAge(t *testing.T) {
	ci.Parallel(t)
	r := newAuditRig(t)
	r.cfg.RotateBytes, r.cfg.RotateDuration = 0, 24*time.Hour
	r.opened = r.clock
	must.NoError(t, r.record())
	r.clock = r.clock.Add(25 * time.Hour)
	r.renameHook = func(string, string) error { return errors.New("no rename today") }
	must.NoError(t, r.record())
	must.Len(t, 0, r.Rotated())

	r.renameHook = nil
	r.clock = r.clock.Add(auditRotateRetry)
	must.NoError(t, r.record())
	must.Len(t, 1, r.Rotated())

	// The new file has its own age
	r.clock = r.clock.Add(time.Hour)
	must.NoError(t, r.record())
	must.Len(t, 1, r.Rotated())
	r.requireAll()
}

func TestAuditFile_CloseFails(t *testing.T) {
	ci.Parallel(t)
	r := newAuditRig(t)
	must.NoError(t, r.record())
	must.NoError(t, r.f.Close()) // so the close of the rotation fails

	must.NoError(t, r.record())
	must.Len(t, 1, r.Rotated())
	must.Eq(t, 1, r.warnings())
	r.requireAll()
}

// The rename works, but the new file cannot be created: the renamed file takes
// the records until it can.
func TestAuditFile_NewFileFails(t *testing.T) {
	ci.Parallel(t)
	r := newAuditRig(t)
	must.NoError(t, r.record())
	r.renameHook = func(from, to string) error {
		if err := os.Rename(from, to); err != nil {
			return err
		}
		return os.Mkdir(from, 0o700) // nobody can open a directory for writing
	}
	for range 5 {
		must.NoError(t, r.record())
	}
	must.Len(t, 1, r.Rotated())
	must.Eq(t, 1, r.renames)
	must.Eq(t, 1, r.warnings())

	must.NoError(t, os.Remove(r.path))
	r.renameHook = nil
	r.clock = r.clock.Add(auditRotateRetry)
	must.NoError(t, r.record())
	must.FileExists(t, r.path)
	must.Len(t, 1, r.Rotated())
	r.requireAll()
}

// Nothing can be written: the record is refused, and the next call finds the
// file again as soon as it can be opened.
func TestAuditFile_NoFileAtAll(t *testing.T) {
	ci.Parallel(t)
	r := newAuditRig(t)
	must.NoError(t, r.record())
	var rotated, saved string
	r.renameHook = func(from, to string) error {
		rotated, saved = to, filepath.Join(t.TempDir(), "saved")
		return errors.Join(os.Rename(from, saved), os.Mkdir(from, 0o700), os.Mkdir(to, 0o700))
	}
	must.Error(t, r.record())
	must.Error(t, r.record())

	must.NoError(t, os.Remove(r.path))
	must.NoError(t, os.Remove(rotated))
	must.NoError(t, os.Rename(saved, rotated))
	r.renameHook = nil
	must.NoError(t, r.record())
	r.requireAll()

	// Closed on purpose is different: it stays closed
	must.NoError(t, r.Close())
	must.Error(t, r.record())
	must.NoError(t, r.Close())
}

// A device that has lost its file and is then closed does not open it again.
func TestAuditFile_CloseWithoutFile(t *testing.T) {
	ci.Parallel(t)
	r := newAuditRig(t)
	must.NoError(t, r.record())
	r.renameHook = func(from, to string) error {
		return errors.Join(os.Remove(from), os.Mkdir(from, 0o700), os.Mkdir(to, 0o700))
	}
	must.Error(t, r.record())
	must.NoError(t, r.Close())
	must.NoError(t, os.Remove(r.path))
	must.Error(t, r.record())
	must.FileNotExists(t, r.path)
}

// The rotation by age stays due when the file is lost for a while in between.
func TestAuditFile_NoFileAtAll_ByAge(t *testing.T) {
	ci.Parallel(t)
	r := newAuditRig(t)
	r.cfg.RotateBytes, r.cfg.RotateDuration = 0, 24*time.Hour
	r.opened = r.clock
	must.NoError(t, r.record())
	r.clock = r.clock.Add(25 * time.Hour)
	saved := r.path + "-saved"
	r.renameHook = func(from, _ string) error {
		return errors.Join(errors.New("no rename today"), os.Rename(from, saved), os.Mkdir(from, 0o700))
	}
	must.Error(t, r.record())

	must.NoError(t, os.Remove(r.path))
	must.NoError(t, os.Rename(saved, r.path))
	r.renameHook = nil
	must.NoError(t, r.record())
	must.Len(t, 0, r.Rotated())
	r.clock = r.clock.Add(auditRotateRetry)
	must.NoError(t, r.record())
	must.Len(t, 1, r.Rotated())
	r.requireAll()
}

// A write that ended half way, in this run or in one before, does not damage the
// next record: that begins on a line of its own.
func TestAuditFile_HalfLine(t *testing.T) {
	ci.Parallel(t)
	entry := &audit.Entry{Type: "response", Path: "app/db", Operation: "read"}
	for name, before := range map[string]func(t *testing.T, d *AuditFile) *AuditFile{
		"write fails": func(t *testing.T, d *AuditFile) *AuditFile {
			must.NoError(t, d.f.Close())
			must.Error(t, d.Log(context.Background(), entry))
			return d
		},
		"restart": func(t *testing.T, d *AuditFile) *AuditFile {
			must.NoError(t, d.Close())
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := AuditFileConfig{Path: filepath.Join(t.TempDir(), "audit.log")}
			d, err := NewAuditFile(cfg, hclog.NewNullLogger())
			must.NoError(t, err)
			must.NoError(t, d.Log(context.Background(), entry))

			half, err := os.OpenFile(cfg.Path, os.O_WRONLY|os.O_APPEND, 0)
			must.NoError(t, err)
			_, err = half.WriteString(`{"time":"20`)
			must.NoError(t, err)
			must.NoError(t, half.Close())

			if d = before(t, d); d == nil {
				d, err = NewAuditFile(cfg, hclog.NewNullLogger())
				must.NoError(t, err)
			}
			t.Cleanup(func() { _ = d.Close() })
			must.NoError(t, d.Log(context.Background(), entry))
			must.NoError(t, d.Log(context.Background(), entry))

			data, err := os.ReadFile(cfg.Path)
			must.NoError(t, err)
			lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			must.Len(t, 4, lines)
			for i, line := range lines {
				must.Eq(t, i != 1, json.Valid([]byte(line)), must.Sprintf("line %d: %s", i, line))
			}
			must.Eq(t, int64(len(data)), d.size)
		})
	}
}

// auditErrors runs fn and returns how often it counted a failure, by operation.
// The metrics are global: the caller must not be a parallel test.
func auditErrors(t *testing.T, fn func()) map[string]int {
	t.Helper()
	sink := metrics.NewInmemSink(time.Hour, 2*time.Hour)
	cfg := metrics.DefaultConfig("norca")
	cfg.EnableHostname, cfg.EnableRuntimeMetrics = false, false
	_, err := metrics.NewGlobal(cfg, sink)
	must.NoError(t, err)
	defer func() { _, _ = metrics.NewGlobal(cfg, &metrics.BlackholeSink{}) }()
	fn()

	got := map[string]int{}
	for _, interval := range sink.Data() {
		for _, c := range interval.Counters {
			must.Eq(t, "norca.server.secrets.audit_errors", c.Name)
			must.Len(t, 1, c.Labels)
			must.Eq(t, "operation", c.Labels[0].Name)
			got[c.Labels[0].Value] += int(c.Sum)
		}
	}
	return got
}

// Every failure is counted, also those that the log leaves out: a rotation that
// fails, and a record that is refused.
func TestAuditFile_CountsFailures(t *testing.T) {
	noRename := func(string, string) error { return errors.New("no rename today") }

	t.Run("no failure", func(t *testing.T) {
		r := newAuditRig(t)
		must.MapEmpty(t, auditErrors(t, func() {
			must.NoError(t, r.record())
			must.NoError(t, r.record())
			must.Len(t, 1, r.Rotated())
			// A device that is closed on purpose has not failed
			must.NoError(t, r.Close())
			must.Error(t, r.record())
		}))
	})
	t.Run("rotation", func(t *testing.T) {
		r := newAuditRig(t)
		r.renameHook = noRename
		must.Eq(t, map[string]int{"rotate": 3}, auditErrors(t, func() {
			must.NoError(t, r.record())
			for range 3 {
				must.NoError(t, r.record())
				must.NoError(t, r.record()) // in the pause: no other try
				r.clock = r.clock.Add(auditRotateRetry)
			}
		}))
		must.Eq(t, 1, r.warnings())
	})
	t.Run("write", func(t *testing.T) {
		r := newAuditRig(t)
		r.cfg.RotateBytes = 0
		must.Eq(t, map[string]int{"write": 1}, auditErrors(t, func() {
			must.NoError(t, r.f.Close())
			must.Error(t, r.record())
			must.NoError(t, r.record())
		}))
	})
	t.Run("no file", func(t *testing.T) {
		r := newAuditRig(t)
		must.NoError(t, r.record())
		r.renameHook = func(from, to string) error {
			return errors.Join(os.Remove(from), os.Mkdir(from, 0o700), os.Mkdir(to, 0o700))
		}
		must.Eq(t, map[string]int{"rotate": 1, "write": 2}, auditErrors(t, func() {
			must.Error(t, r.record())
			must.Error(t, r.record())
		}))
	})
}
