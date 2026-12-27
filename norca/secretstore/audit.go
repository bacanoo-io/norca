// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package secretstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/secretstore/ubix/export/audit"
	"github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
)

// The audit trail of the secret store uses uBixVault's audit broker: every
// access is fanned out to the configured devices, and the broker is fail
// closed, so an access that cannot be recorded is refused. uBixVault's
// audit.Entry only knows the fields of its own HTTP API, so the store
// attaches the full Norca record (structs.SecretAccessEvent) to the context
// of the Log call; Norca's devices render that record.

type auditRecordKey struct{}

// WithAuditRecord returns a context carrying the audit record of an access,
// for the devices of an audit broker.
func WithAuditRecord(ctx context.Context, rec *structs.SecretAccessEvent) context.Context {
	return context.WithValue(ctx, auditRecordKey{}, rec)
}

// AuditRecordFrom returns the audit record carried by the context, or nil.
func AuditRecordFrom(ctx context.Context) *structs.SecretAccessEvent {
	rec, _ := ctx.Value(auditRecordKey{}).(*structs.SecretAccessEvent)
	return rec
}

// AuditFileConfig configures the append-only audit file of a server.
type AuditFileConfig struct {
	// Path is the file the records are appended to.
	Path string

	// RotateBytes rotates the file before it grows beyond this size; 0
	// disables size based rotation.
	RotateBytes int64

	// RotateDuration rotates the file once it is older than this; 0
	// disables time based rotation.
	RotateDuration time.Duration

	// RotateMaxFiles is the number of rotated files kept; older ones are
	// deleted. 0 keeps all of them.
	RotateMaxFiles int
}

const (
	// auditRotatedFormat is the time in the name of a rotated file.
	auditRotatedFormat = "20060102T150405.000000000Z"

	// auditRotateRetry is the pause before a failed rotation is tried again.
	auditRotateRetry = 10 * time.Second

	// auditReportInterval is the shortest time between two warnings about
	// failed rotations.
	auditReportInterval = time.Minute

	// The operations that the counter of the failures names: a record that was
	// refused because it could not be written, and a rotation that failed.
	auditOpWrite  = "write"
	auditOpRotate = "rotate"
)

// countAuditError counts a failure of the audit file, also one that the log
// leaves out.
func countAuditError(operation string) {
	metrics.IncrCounterWithLabels([]string{"server", "secrets", "audit_errors"}, 1,
		[]metrics.Label{{Name: "operation", Value: operation}})
}

// AuditFile is an audit device that appends one JSON line per record to a
// file and rotates it by size and age. A rotated file is renamed to
// "<path>.<UTC timestamp>". It never writes a secret value: the records do
// not contain any.
//
// A record is refused only if it cannot be written. A rotation that fails is
// not a reason: the device goes on with the file it has, reports the failure in
// the log and tries again after a pause. The counter
// norca.server.secrets.audit_errors has both failures.
type AuditFile struct {
	cfg    AuditFileConfig
	now    func() time.Time
	rename func(from, to string) error
	logger hclog.Logger

	mu     sync.Mutex
	closed bool

	// f is the file the records go to. It is nil once the device is closed,
	// and also while no file can be opened; the next record tries again then.
	f      *os.File
	size   int64
	opened time.Time

	// halfLine says that the last write into f ended in the middle of a line.
	halfLine bool

	// current is where the file with the latest records is: the configured
	// path, or the name of the rotated file while no new one can be created.
	current string

	// retryAt is when a failed rotation may be tried again, reported is when
	// a failure was last written to the log.
	retryAt  time.Time
	reported time.Time
}

var _ audit.Device = (*AuditFile)(nil)

// NewAuditFile opens (or creates) the audit file for appending. The logger gets
// the failures that do not refuse a record.
func NewAuditFile(cfg AuditFileConfig, logger hclog.Logger) (*AuditFile, error) {
	if cfg.Path == "" {
		return nil, fmt.Errorf("secret store audit: no file path")
	}
	d := &AuditFile{cfg: cfg, now: time.Now, rename: os.Rename, logger: logger}
	if err := d.open(cfg.Path); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *AuditFile) open(path string) error {
	// The path is operator configuration, not request input.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("secret store audit: open %q: %w", path, err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return fmt.Errorf("secret store audit: stat %q: %w", path, err)
	}
	d.f, d.size, d.opened, d.current = f, info.Size(), d.now(), path
	if info.Mode().IsRegular() && info.Size() > 0 {
		d.halfLine = endsInLine(path, info.Size())
		// The file keeps its age over a restart of the server
		if begin := firstRecord(path, info.ModTime()); begin.Before(d.opened) {
			d.opened = begin
		}
	}
	return nil
}

// firstRecord returns the time of the first record of a file, or other if it can't be read.
func firstRecord(path string, other time.Time) time.Time {
	f, err := os.Open(path)
	if err != nil {
		return other
	}
	defer f.Close()
	var line struct {
		Time time.Time `json:"time"`
	}
	if err := json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&line); err != nil || line.Time.IsZero() {
		return other
	}
	return line.Time
}

// endsInLine reports whether the last byte of a file is not the end of a line. A
// file that cannot be read counts as complete.
func endsInLine(path string, size int64) bool {
	if size == 0 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	last := make([]byte, 1)
	if _, err := f.ReadAt(last, size-1); err != nil {
		return false
	}
	return last[0] != '\n'
}

// reopen opens a file for the records after the device has lost the one it had:
// the configured path, else the file with the latest records.
func (d *AuditFile) reopen() error {
	opened := d.opened
	err := d.open(d.cfg.Path)
	if err != nil && (d.current == d.cfg.Path || d.open(d.current) != nil) {
		return err
	}
	if d.size > 0 {
		// Not a new file, so it keeps its age and the rotation stays due
		d.opened = opened
	}
	return nil
}

// auditLine is the on-disk shape of a record.
type auditLine struct {
	Time      string   `json:"time"`
	Type      string   `json:"type"`
	Region    string   `json:"region,omitempty"`
	Server    string   `json:"server,omitempty"`
	Namespace string   `json:"namespace,omitempty"`
	Path      string   `json:"path"`
	Version   uint64   `json:"version,omitempty"`
	Versions  []uint64 `json:"versions,omitempty"`
	Operation string   `json:"operation"`
	// Backup and BackupVersion are the source of a restored value.
	Backup        string                  `json:"backup,omitempty"`
	BackupVersion uint64                  `json:"backup_version,omitempty"`
	Result        string                  `json:"result,omitempty"`
	Error         string                  `json:"error,omitempty"`
	Accessor      *structs.SecretAccessor `json:"accessor,omitempty"`
}

// Log implements audit.Device. It renders the Norca record of the context,
// or the uBixVault entry if there is none.
func (d *AuditFile) Log(ctx context.Context, e *audit.Entry) error {
	line := auditLine{
		Time:      e.Time.UTC().Format(time.RFC3339Nano),
		Type:      e.Type,
		Path:      e.Path,
		Operation: e.Operation,
	}
	if rec := AuditRecordFrom(ctx); rec != nil {
		line.Region = rec.Region
		line.Server = rec.Server
		line.Namespace = rec.Namespace
		line.Path = rec.Path
		line.Version = rec.Version
		line.Versions = rec.Versions
		line.Backup = rec.BackupID
		line.BackupVersion = rec.BackupVersion
		line.Operation = rec.Operation
		line.Accessor = rec.Accessor
		if e.Type == "response" {
			line.Result = rec.Result
			line.Error = rec.Error
		}
	}
	data, err := json.Marshal(line)
	if err != nil {
		return fmt.Errorf("secret store audit: marshal: %w", err)
	}
	data = append(data, '\n')

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return fmt.Errorf("secret store audit: %q is closed", d.cfg.Path)
	}
	if d.f != nil && d.needsRotation(int64(len(data))) {
		d.rotate()
	}
	if d.f == nil {
		if err := d.reopen(); err != nil {
			countAuditError(auditOpWrite)
			return err
		}
	}
	if d.halfLine {
		data = append([]byte{'\n'}, data...)
	}
	n, err := d.f.Write(data)
	d.size += int64(n)
	if err != nil {
		// The next record opens the file again and sees where it ends
		_ = d.f.Close()
		d.f = nil
		countAuditError(auditOpWrite)
		return fmt.Errorf("secret store audit: write: %w", err)
	}
	d.halfLine = false
	return nil
}

func (d *AuditFile) needsRotation(next int64) bool {
	if d.size == 0 || d.now().Before(d.retryAt) {
		return false
	}
	if d.cfg.RotateBytes > 0 && d.size+next > d.cfg.RotateBytes {
		return true
	}
	return d.cfg.RotateDuration > 0 && d.now().Sub(d.opened) >= d.cfg.RotateDuration
}

// rotate renames the current file, opens a new one and removes the rotated
// files beyond RotateMaxFiles. If that fails, it opens the file with the latest
// records again; d.f is nil if that fails too. The caller holds d.mu.
func (d *AuditFile) rotate() {
	// The file is given back even if Close fails, so the rotation goes on
	closeErr := d.f.Close()
	d.f = nil

	err := d.startNewFile()
	if err == nil {
		if closeErr != nil {
			d.report("failed to close the rotated secret store audit file", closeErr)
		}
		d.prune()
		return
	}
	d.retryAt = d.now().Add(auditRotateRetry)
	// Without a file here, Log tries once more and refuses the record
	_ = d.reopen()
	d.report("failed to rotate the secret store audit file, will try again", errors.Join(closeErr, err))
}

// startNewFile gives the file of the configured path its rotated name, unless an
// earlier try did that already, and opens a new file.
func (d *AuditFile) startNewFile() error {
	if d.current == d.cfg.Path {
		rotated := d.cfg.Path + "." + d.now().UTC().Format(auditRotatedFormat)
		if err := d.rename(d.cfg.Path, rotated); err != nil {
			return err
		}
		d.current = rotated
	}
	return d.open(d.cfg.Path)
}

// report counts a failure of a rotation and writes it to the log, but to the log
// not more often than once in auditReportInterval.
func (d *AuditFile) report(msg string, err error) {
	countAuditError(auditOpRotate)
	now := d.now()
	if !d.reported.IsZero() && now.Sub(d.reported) < auditReportInterval {
		return
	}
	d.reported = now
	d.logger.Warn(msg, "path", d.cfg.Path, "current_file", d.current, "error", err)
}

// prune removes the oldest rotated files beyond RotateMaxFiles.
func (d *AuditFile) prune() {
	if d.cfg.RotateMaxFiles <= 0 {
		return
	}
	rotated := d.Rotated()
	for len(rotated) > d.cfg.RotateMaxFiles {
		_ = os.Remove(rotated[0])
		rotated = rotated[1:]
	}
}

// Rotated returns the paths of the rotated files, oldest first. Other files beside the
// audit file, such as the archives of another program, are not among them.
func (d *AuditFile) Rotated() []string {
	dir, base := filepath.Split(d.cfg.Path)
	if dir == "" {
		dir = "."
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		suffix, ok := strings.CutPrefix(e.Name(), base+".")
		if _, err := time.Parse(auditRotatedFormat, suffix); ok && err == nil && !e.IsDir() {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	// The timestamp suffix sorts chronologically.
	sort.Strings(out)
	return out
}

// Close implements audit.Device.
func (d *AuditFile) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	if d.f == nil {
		return nil
	}
	err := d.f.Close()
	d.f = nil
	return err
}
