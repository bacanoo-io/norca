// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/norca/admission"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/version"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-memdb"
	metrics "github.com/hashicorp/go-metrics"
)

// cleanupTimeout bounds the removal of what a failed backup uploaded.
const cleanupTimeout = time.Minute

// lookInterval is the time between two looks whether a scheduled backup is due.
const lookInterval = 10 * time.Second

// lookTimeout bounds a look whether a backup is there.
const lookTimeout = 10 * time.Second

// Snapshot is a Raft snapshot archive taken for a backup.
type Snapshot interface {
	Index() uint64
	Term() uint64

	// NewReader returns a reader of the whole archive. It may be called
	// once per destination.
	NewReader() (io.Reader, error)
	Close() error
}

// Deps are the server functions the manager uses.
type Deps struct {
	Logger hclog.Logger

	// Region of the server.
	Region string

	// ServerName is the name of this server, recorded as the server that
	// took a backup (TakenBy).
	ServerName string

	// Delegate, if set, asks an observer to take a backup (backup
	// prefer_observer) and returns its record, which the leader then writes
	// to Raft. An error wrapping ErrDelegateRefused means that no observer
	// started anything: the leader takes the backup itself with the same
	// ID. Any other error leaves it open whether an observer still uploads.
	Delegate func(ctx context.Context, req *DelegateRequest) (*structs.BackupRecord, error)

	// TakenByObserver, if set, is called when the leader finishes a backup
	// that an observer took.
	TakenByObserver func()

	// ServersReady reports whether every server runs a Norca version that
	// knows the backup Raft messages.
	ServersReady func() bool

	// Snapshot takes a Raft snapshot (helper/snapshot.New).
	Snapshot func() (Snapshot, error)

	// Keyring returns the root keys of the local keyring.
	Keyring func() ([]*structs.RootKey, error)

	// SecretStoreKey, if set, returns the key of the secret store core
	// (Norca), or nil if the store is not initialized. It is written next to
	// the keyring, so a restore can re-wrap it with the seals of the region.
	SecretStoreKey func() ([]byte, error)

	// KeyringReady, if set, reports whether the keyring is initialized;
	// scheduled backups that include the keyring wait for it.
	KeyringReady func() bool

	// ConsulKV, if set, exports the key-value bucket of the Consul KV of
	// the system bus (Norca), consulkv.Encode; nil without a bus or bucket.
	ConsulKV func(ctx context.Context) ([]byte, error)

	// State returns the current state store.
	State func() *state.StateStore

	// Apply writes a Raft message and returns its index.
	Apply func(msgType structs.MessageType, req any) (uint64, error)
}

// SaveOptions are the options of a single backup.
type SaveOptions struct {
	Trigger string
	Labels  map[string]string
	Pin     bool

	// Started, if set, is called with the backup ID once the snapshot is
	// taken.
	Started func(id string)

	// ID, if set, is the ID of the backup (given by the leader to a backup
	// an observer takes); otherwise it is made from the snapshot index.
	ID string

	// superseded, if set, is the failed record of the ID an observer was
	// asked with, when the leader takes the backup under a new ID instead.
	superseded *structs.BackupRecord
}

// Manager takes the scheduled and manual backups of a region on the leader,
// applies the retention, and reads backups back for browsing and restore.
type Manager struct {
	logger hclog.Logger
	deps   *Deps

	mu       sync.Mutex
	cfg      *Config
	dests    []Destination
	destsErr error
	signer   *signer
	trusted  []*admission.TrustedKey
	leader   bool
	ctx      context.Context
	cancel   context.CancelFunc
	wakeCh   chan struct{}

	// runLock serializes backups and retention runs.
	runLock sync.Mutex

	// recordsLock is held from the look at the record of a backup until the write that
	// follows from it: the deletion, a pin, labels, or a restore of the backup.
	recordsLock sync.Mutex

	// manifestLock is held while the objects of a backup are deleted, and while the
	// manifest of one that is there is written again.
	manifestLock sync.Mutex

	// failures counts consecutive failures per destination.
	failures map[string]int

	// cache holds the most recently loaded backup.
	cache loadCache

	// restoreLock serializes full restores and their approvals.
	restoreLock sync.Mutex
}

// TryLockRestore takes the lock of full restores, without waiting. It
// returns false if a full restore request is being created or run.
func (m *Manager) TryLockRestore() bool {
	return m.restoreLock.TryLock()
}

// UnlockRestore releases the lock taken by TryLockRestore.
func (m *Manager) UnlockRestore() {
	m.restoreLock.Unlock()
}

// New returns a manager. An invalid configuration is reported by SetConfig
// errors and leaves backups unconfigured.
func New(cfg *Config, deps *Deps) *Manager {
	if deps.Logger == nil {
		deps.Logger = hclog.NewNullLogger()
	}
	m := &Manager{
		logger:   deps.Logger.Named("backup"),
		deps:     deps,
		wakeCh:   make(chan struct{}, 1),
		failures: make(map[string]int),
	}
	if err := m.SetConfig(cfg); err != nil {
		m.logger.Error("invalid backup configuration", "error", err)
	}
	return m
}

// SetConfig replaces the configuration, for example on a reload.
func (m *Manager) SetConfig(cfg *Config) error {
	if cfg == nil {
		cfg = DefaultConfig()
	}
	cfg = cfg.Copy()

	var dests []Destination
	err := cfg.Validate()
	if err == nil {
		for _, dcfg := range cfg.Destinations {
			d, derr := NewDestination(dcfg, cfg, m.deps.Region)
			if derr != nil {
				err = fmt.Errorf("destination %q: %w", dcfg.Name, derr)
				dests = nil
				break
			}
			if dd, ok := d.(*dirDestination); ok {
				dd.server = true
			}
			dests = append(dests, d)
		}
	}

	var key *signer
	var trusted []*admission.TrustedKey
	if err == nil {
		if key, trusted, err = cfg.Signing.load(); err != nil {
			err = fmt.Errorf("signing: %w", err)
			dests = nil
		}
	}
	if key != nil && len(trusted) > 0 && !slices.ContainsFunc(trusted, func(k *admission.TrustedKey) bool { return k.ID == key.id }) {
		m.logger.Warn("the trusted keys of the backups do not have the key that signs them: a restore will refuse the new ones", "key_id", key.id)
	}

	m.mu.Lock()
	m.cfg = cfg
	m.dests = dests
	m.destsErr = err
	m.signer = key
	m.trusted = trusted
	m.mu.Unlock()

	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
	return err
}

// Config returns the current configuration.
func (m *Manager) Config() *Config {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

// signingKeys returns the key that signs backups, if any, and the trusted ones.
func (m *Manager) signingKeys() (*signer, []*admission.TrustedKey) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.signer, m.trusted
}

// fingerprint is that of the configuration and of the key that signs backups.
func (m *Manager) fingerprint(cfg *Config) string {
	key, _ := m.signingKeys()
	if key == nil {
		return cfg.Fingerprint()
	}
	return cfg.Fingerprint() + "/" + key.id
}

func (m *Manager) configAndDestinations() (*Config, []Destination, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.destsErr != nil {
		return m.cfg, nil, fmt.Errorf("invalid backup configuration: %w", m.destsErr)
	}
	if !m.cfg.Configured() {
		return m.cfg, nil, errors.New("no backup destination is configured")
	}
	return m.cfg, m.dests, nil
}

// destinationsError returns the error of the configuration or of building
// its destinations, if any.
func (m *Manager) destinationsError() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.destsErr
}

// Destination returns the named destination.
func (m *Manager) Destination(name string) (Destination, error) {
	_, dests, err := m.configAndDestinations()
	if err != nil {
		return nil, err
	}
	for _, d := range dests {
		if d.Name() == name {
			return d, nil
		}
	}
	return nil, fmt.Errorf("unknown backup destination %q", name)
}

// SetLeader starts or stops the scheduler.
func (m *Manager) SetLeader(leader bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if leader == m.leader {
		return
	}
	m.leader = leader
	if leader {
		m.ctx, m.cancel = context.WithCancel(context.Background())
		go m.run(m.ctx)
	} else {
		m.cancel()
		m.ctx, m.cancel = nil, nil
	}
}

// leaderContext returns the context of the current leadership.
func (m *Manager) leaderContext() (context.Context, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.leader {
		return nil, errors.New("backups can only be taken on the leader")
	}
	return m.ctx, nil
}

// scheduler is what the scheduler loop of a leader remembers.
type scheduler struct {
	// cleaned is set when the leftovers were removed, or that was tried.
	cleaned bool

	// checked is the configuration whose destinations were checked last.
	checked *Config

	notReadyLogged   bool
	datedAheadLogged string
}

// run is the scheduler loop of the leader.
func (m *Manager) run(ctx context.Context) {
	var s scheduler
	for {
		wait := lookInterval
		err := panics.Pass(m.logger, "backup", func() error {
			wait = m.runDue(ctx, &s)
			return nil
		})
		if err != nil {
			// The backup may have no record and still be due: it is not taken all the time.
			wait = max(wait, m.Config().RetryInterval)
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-m.wakeCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// runDue takes the scheduled backup when it is due, and returns how long to wait until the
// next look.
func (m *Manager) runDue(ctx context.Context, s *scheduler) time.Duration {
	for ctx.Err() == nil {
		cfg := m.Config()

		if s.checked != cfg && cfg.Configured() {
			s.checked = cfg
			m.checkSharedStorage(ctx)
		}

		switch {
		case !cfg.Enabled || !cfg.Configured():
		case m.destinationsError() != nil:
			// SetConfig reported it; a save would fail at once, without a
			// record, and stay due.
		case !m.deps.ServersReady():
			if !s.notReadyLogged {
				m.logger.Warn("scheduled backups wait until all servers run a Norca version that supports them")
				s.notReadyLogged = true
			}
		case cfg.IncludeKeyring && m.deps.KeyringReady != nil && !m.deps.KeyringReady():
			return time.Second
		default:
			if !s.cleaned {
				s.cleaned = true
				m.removeLeftovers(ctx, cfg)
			}
			records, err := m.deps.State().BackupsList(nil)
			if err != nil {
				m.logger.Error("failed to read backup records", "error", err)
				break
			}
			now := time.Now()
			m.emitAgeMetric(records, now)
			st := cfg.schedule(records, m.deps.Region, now)
			if st.datedAhead != nil && st.datedAhead.ID != s.datedAheadLogged {
				s.datedAheadLogged = st.datedAhead.ID
				m.logger.Warn("the time of a backup is still to come: the clock of this server or of the one that took it is wrong; "+
					"the backup does not count for the schedule", "backup_id", st.datedAhead.ID, "taken_by", st.datedAhead.TakenBy)
			}
			if st.due.IsZero() {
				// The schedule has no next time.
				break
			}
			if !now.Before(st.due) {
				_, err := m.save(ctx, SaveOptions{Trigger: structs.BackupTriggerSchedule})
				if err != nil && ctx.Err() == nil {
					// A failure may have left no record (the configuration
					// changed, the Raft write failed): the backup is still
					// due then, so wait before the next look.
					m.logger.Error("scheduled backup failed", "error", err)
					break
				}
				continue
			}
			return min(time.Until(st.due), lookInterval)
		}
		return lookInterval
	}
	return 0
}

// removeLeftovers removes what a leader that is gone left behind of a backup it did not
// finish: incomplete uploads, and whole objects without a manifest and without a record.
func (m *Manager) removeLeftovers(ctx context.Context, cfg *Config) {
	_, dests, err := m.configAndDestinations()
	if err != nil {
		return
	}
	m.runLock.Lock()
	defer m.runLock.Unlock()
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	for _, d := range dests {
		n, err := d.AbortIncompleteUploads(ctx, "")
		if err != nil {
			m.logger.Warn("failed to abort incomplete uploads", "destination", d.Name(), "error", err)
			continue
		}
		if n > 0 {
			m.logger.Info("aborted incomplete backup uploads", "destination", d.Name(), "count", n)
		}
		if dcfg := cfg.Destination(d.Name()); dcfg == nil || !dcfg.Prune {
			continue
		}
		if err := m.removeUnfinished(ctx, cfg, d); err != nil {
			m.logger.Warn("failed to remove the objects of unfinished backups", "destination", d.Name(), "error", err)
		}
	}
}

// removeUnfinished deletes the folders of backups that have neither a manifest nor a
// record, and are too old to be still written. One with a manifest is a whole backup and
// stays: a restore can bring back a state that does not know it.
func (m *Manager) removeUnfinished(ctx context.Context, cfg *Config, d Destination) error {
	keys, err := d.BackupKeys(ctx)
	if err != nil {
		return err
	}
	whole := make(map[string]bool)
	for _, key := range keys {
		id, name, _ := splitKey(key)
		whole[id] = whole[id] || name == ManifestKey
	}
	for id, ok := range whole {
		started, _, err := ParseID(id)
		if ok || err != nil || time.Since(started) < 2*cfg.Timeout {
			continue
		}
		if record, err := m.deps.State().BackupByID(nil, id); err != nil {
			return err
		} else if record != nil {
			continue
		}
		// The list can be incomplete, so the manifest is asked for as well.
		folder, _ := PathFor(id)
		if _, err := d.Size(ctx, path.Join(folder, ManifestKey)); !errors.Is(err, ErrNotFound) {
			continue
		}
		if err := d.DeletePrefix(ctx, folder+"/"); err != nil {
			return err
		}
		m.logger.Info("removed the objects of a backup that was not finished", "destination", d.Name(), "backup_id", id)
	}
	return nil
}

// checkSharedStorage warns when the newest backup that the records list on a
// directory destination is missing there: the directory is not the same
// storage on every server of the region, and the new leader can't read the
// backups the previous one wrote.
func (m *Manager) checkSharedStorage(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, lookTimeout)
	defer cancel()
	_, dests, err := m.configAndDestinations()
	if err != nil {
		return
	}
	records, err := m.deps.State().BackupsList(nil)
	if err != nil {
		return
	}
	for _, dest := range dests {
		d, ok := dest.(*dirDestination)
		if !ok {
			continue
		}
		var newest *structs.BackupRecord
		for _, r := range records {
			st := r.Destination(d.name)
			if !r.Usable() || st == nil || st.Status != structs.BackupDestinationStatusVerified {
				continue
			}
			if newest == nil || r.StartedAt.After(newest.StartedAt) {
				newest = r
			}
		}
		if newest == nil {
			continue
		}
		if found, err := d.exists(ctx, newest.Path); err == nil && !found {
			m.logger.Warn("backup missing on a directory destination", "destination", d.name, "backup_id", newest.ID,
				"error", sharedStorageHint(d, newest))
		}
	}
}

func (m *Manager) emitAgeMetric(records []*structs.BackupRecord, now time.Time) {
	var last time.Time
	for _, b := range records {
		if b.Whole() && !isDatedAhead(b, now) && b.CompletedAt.After(last) {
			last = b.CompletedAt
		}
	}
	if last.IsZero() {
		return
	}
	metrics.SetGauge([]string{"server", "backup", "last_success_age_seconds"}, float32(now.Sub(last).Seconds()))
}

// Save takes a backup on the leader and waits for it. With a Started
// callback the caller learns the ID as soon as the snapshot is taken (or, for
// a backup an observer takes, as soon as it is asked).
func (m *Manager) Save(opts SaveOptions) (*structs.BackupRecord, error) {
	ctx, err := m.leaderContext()
	if err != nil {
		return nil, err
	}
	if opts.Trigger == "" {
		opts.Trigger = structs.BackupTriggerManual
	}
	return m.save(ctx, opts)
}

// delegateWait is how long an observer waits for the writes of before the request.
const delegateWait = 5 * time.Second

// ErrDelegateRefused is wrapped by the errors of a delegated backup that
// nothing was started for.
var ErrDelegateRefused = errors.New("the observer refused the backup")

// DelegateRequest asks an observer to take a backup for the leader.
type DelegateRequest struct {
	// ID is the ID the leader gave the backup.
	ID      string
	Trigger string
	Labels  map[string]string
	Pin     bool

	// Fingerprint is the fingerprint of the leader's backup configuration;
	// the observer takes the backup only with the same one.
	Fingerprint string
}

func (m *Manager) save(ctx context.Context, opts SaveOptions) (*structs.BackupRecord, error) {
	cfg, dests, err := m.configAndDestinations()
	if err != nil {
		return nil, err
	}
	if !m.deps.ServersReady() {
		return nil, errors.New("all servers must run a Norca version that supports backups")
	}

	m.runLock.Lock()
	defer m.runLock.Unlock()

	// The pre-restore backup must hold the last state: the leader takes it.
	if cfg.PreferObserver && m.deps.Delegate != nil && opts.Trigger != structs.BackupTriggerPreRestore {
		if record, done, err := m.delegate(ctx, cfg, dests, &opts); done {
			return record, err
		}
	}

	tctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	record, err := m.finish(ctx, cfg, dests, m.take(tctx, cfg, dests, opts, ""))
	if opts.superseded != nil && record != nil {
		m.noteReplacement(opts.superseded, record)
	}
	return record, err
}

// noteReplacement names, in the failed record of the ID an observer was
// asked with, the backup the leader took instead: a caller that was given
// that ID (a detached Save) finds the real backup through it.
func (m *Manager) noteReplacement(superseded, record *structs.BackupRecord) {
	if record.ID == superseded.ID {
		return
	}
	updated := superseded.Copy()
	updated.StatusDescription += fmt.Sprintf("; the leader took backup %s instead (%s)", record.ID, record.Status)
	if _, err := m.upsert(updated); err != nil {
		m.logger.Warn("failed to note the replacement of a backup", "backup_id", superseded.ID, "replacement", record.ID, "error", err)
	}
}

// delegate asks an observer to take the backup. It reports done when the
// backup is finished (or recorded as failed); otherwise the leader takes it
// itself, with the ID in opts.ID if one was given to the caller already.
func (m *Manager) delegate(ctx context.Context, cfg *Config, dests []Destination, opts *SaveOptions) (*structs.BackupRecord, bool, error) {
	index, _ := m.deps.State().LatestIndex()
	start := time.Now().UTC()
	id := NewID(start, index)
	if opts.Started != nil {
		opts.Started(id)
		opts.Started = nil
	}
	opts.ID = id

	dctx, cancel := context.WithTimeout(ctx, cfg.Timeout+time.Minute)
	defer cancel()
	record, err := m.deps.Delegate(dctx, &DelegateRequest{
		ID:          id,
		Trigger:     opts.Trigger,
		Labels:      maps.Clone(opts.Labels),
		Pin:         opts.Pin,
		Fingerprint: m.fingerprint(cfg),
	})
	switch {
	case errors.Is(err, ErrDelegateRefused):
		m.logger.Info("no observer takes the backup, the leader takes it", "backup_id", id, "reason", err.Error())
		return nil, false, nil
	case err != nil:
		// An observer may still be uploading under this ID: record it as
		// failed and take the backup under a new one.
		m.logger.Warn("the observer did not finish the backup, the leader takes a new one", "backup_id", id, "error", err)
		m.supersede(opts, id, start, dests, fmt.Errorf("the observer did not finish the backup: %w", err))
		return nil, false, nil
	}
	if err := m.checkDelegated(record, id, dests); err != nil {
		// The observer may have uploaded under this ID.
		m.logger.Warn("invalid record of an observer backup, the leader takes a new one", "backup_id", id, "error", err)
		m.supersede(opts, id, start, dests, fmt.Errorf("invalid record of the observer backup: %w", err))
		return nil, false, nil
	}
	if record.Status == structs.BackupStatusFailed {
		// The observer removed what it uploaded: the leader can use the ID.
		m.logger.Warn("the backup on the observer failed, the leader takes it", "backup_id", id,
			"observer", record.TakenBy, "error", record.StatusDescription)
		return nil, false, nil
	}
	metrics.IncrCounter([]string{"server", "backup", "taken_by_observer"}, 1)
	if m.deps.TakenByObserver != nil {
		m.deps.TakenByObserver()
	}
	record, err = m.finish(ctx, cfg, dests, record)
	return record, true, err
}

// supersede records the ID an observer was asked with as failed and makes
// the leader take the backup under a new ID. The caller may have been given
// the ID already, so it always gets a record. The record lists every
// destination as failed, so that deleting it (manually or by the retention)
// removes what the observer uploaded, or still uploads, under the ID.
func (m *Manager) supersede(opts *SaveOptions, id string, start time.Time, dests []Destination, cause error) {
	failed := &structs.BackupRecord{
		ID: id, Region: m.deps.Region,
		Trigger: opts.Trigger, StartedAt: start, NorcaVersion: version.NorcaVersion,
		NomadVersion: version.Version, Labels: maps.Clone(opts.Labels),
	}
	failed.Path, _ = PathFor(id)
	for _, d := range dests {
		failed.Destinations = append(failed.Destinations, &structs.BackupDestinationStatus{
			Name:     d.Name(),
			Status:   structs.BackupDestinationStatusFailed,
			Error:    cause.Error(),
			Location: d.Location(failed.Path + "/"),
		})
	}
	m.finishFailed(failed, cause)
	opts.ID = ""
	opts.superseded = failed
}

// checkDelegated checks the record an observer returned.
func (m *Manager) checkDelegated(record *structs.BackupRecord, id string, dests []Destination) error {
	if record == nil {
		return errors.New("no record")
	}
	expected, _ := PathFor(id)
	if record.ID != id || record.Path != expected || record.Region != m.deps.Region {
		return fmt.Errorf("record %q (path %q, region %q) is not backup %q of region %q",
			record.ID, record.Path, record.Region, id, m.deps.Region)
	}
	for _, st := range record.Destinations {
		if !slices.ContainsFunc(dests, func(d Destination) bool { return d.Name() == st.Name }) {
			return fmt.Errorf("unknown destination %q", st.Name)
		}
	}
	return nil
}

// TakeDelegated takes a backup for the leader on this server (an observer)
// and returns its record without writing it to Raft; the leader writes it
// and applies the retention. Errors that wrap ErrDelegateRefused are
// returned before anything is started.
func (m *Manager) TakeDelegated(ctx context.Context, req *DelegateRequest) (*structs.BackupRecord, error) {
	refuse := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s", ErrDelegateRefused, fmt.Sprintf(format, a...))
	}
	cfg, dests, err := m.configAndDestinations()
	if err != nil {
		return nil, refuse("%v", err)
	}
	if fp := m.fingerprint(cfg); fp != req.Fingerprint {
		return nil, refuse("its backup configuration differs from the leader's (destinations, encryption, keyring or signing key)")
	}
	if expected, err := PathFor(req.ID); err != nil || expected == "" {
		return nil, refuse("invalid backup ID %q", req.ID)
	}
	if !m.deps.ServersReady() {
		return nil, refuse("not all servers run a Norca version that supports backups")
	}
	if cfg.IncludeKeyring && m.deps.KeyringReady != nil && !m.deps.KeyringReady() {
		return nil, refuse("its keyring is not ready")
	}
	// The ID has the index of the leader: what was written before the request is in the
	// backup.
	given, index, _ := ParseID(req.ID)
	if d := time.Since(given).Abs(); d > archiveTimeTolerance {
		return nil, refuse("its clock and the one of the leader are %s apart", d.Round(time.Second))
	}
	wctx, stop := context.WithTimeout(ctx, delegateWait)
	_, err = m.deps.State().SnapshotMinIndex(wctx, index)
	stop()
	if err != nil {
		return nil, refuse("its state is older than the request: %v", err)
	}
	if cfg.IncludeKeyring {
		// The leader may have a key that this server lacks.
		_, _, missing, err := m.rootKeys()
		if err != nil {
			return nil, refuse("%v", err)
		}
		if len(missing) > 0 {
			return nil, refuse("%s", describeMissingKeys(missing))
		}
	}
	if !m.runLock.TryLock() {
		return nil, refuse("it is taking another backup")
	}
	defer m.runLock.Unlock()

	tctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	opts := SaveOptions{Trigger: req.Trigger, Labels: req.Labels, Pin: req.Pin, ID: req.ID}
	record := m.take(tctx, cfg, dests, opts, req.ID)
	if record.Status == structs.BackupStatusFailed {
		m.logger.Warn("backup for the leader failed", "backup_id", record.ID, "error", record.StatusDescription)
	} else {
		m.logger.Info("backup for the leader taken", "backup_id", record.ID, "status", record.Status)
	}
	return record, nil
}

// take takes a backup: the snapshot, the keyring and the other objects,
// uploaded to every destination and verified, with the manifest written last.
// It returns the record with its status; what was uploaded to a destination
// that failed is removed again. It writes nothing to Raft. id, if set, is the
// ID of the backup; otherwise it is made from the snapshot index.
func (m *Manager) take(ctx context.Context, cfg *Config, dests []Destination, opts SaveOptions, id string) *structs.BackupRecord {
	if id == "" {
		id = opts.ID
	}
	start := time.Now().UTC()
	record := &structs.BackupRecord{
		ID:           id,
		Region:       m.deps.Region,
		Trigger:      opts.Trigger,
		StartedAt:    start,
		NorcaVersion: version.NorcaVersion,
		NomadVersion: version.Version,
		TakenBy:      m.deps.ServerName,
		Labels:       maps.Clone(opts.Labels),
		Pinned:       opts.Pin,
	}
	if id == "" {
		index, _ := m.deps.State().LatestIndex()
		record.ID = NewID(start, index) // until the snapshot is there
	}
	record.Path, _ = PathFor(record.ID)

	err := panics.Pass(m.logger, "backup", func() error {
		return m.fill(ctx, cfg, dests, opts, record, id == "")
	})
	if err != nil {
		record.Status = structs.BackupStatusFailed
		record.StatusDescription = err.Error()
		record.CompletedAt = time.Now().UTC()
		record.Panicked = record.Panicked || errors.Is(err, panics.ErrPass)
	}
	return record
}

// fill is the work of take. The record has its ID already; with newID it gets that of the
// snapshot.
func (m *Manager) fill(ctx context.Context, cfg *Config, dests []Destination, opts SaveOptions, record *structs.BackupRecord, newID bool) error {
	snap, err := m.deps.Snapshot()
	if err != nil {
		return fmt.Errorf("failed to take the snapshot: %w", err)
	}
	defer snap.Close()

	if newID {
		record.ID = NewID(record.StartedAt, snap.Index())
		record.Path, _ = PathFor(record.ID)
	}
	record.RaftIndex = snap.Index()
	record.RaftTerm = snap.Term()
	if opts.Started != nil {
		opts.Started(record.ID)
	}
	record.Summary = Summarize(m.deps.State())
	record.Seals = SealsOf(m.deps.State())

	var keyring []byte
	if cfg.IncludeKeyring {
		if keyring, record.KeyIDs, record.MissingKeys, err = m.rootKeys(); err != nil {
			return err
		}
	}
	var coreKey []byte
	if cfg.IncludeKeyring && m.deps.SecretStoreKey != nil {
		key, err := m.deps.SecretStoreKey()
		if err == nil && key != nil {
			coreKey, err = EncodeSecretStoreKey(key)
			clear(key)
		}
		if err != nil {
			// The backup stays usable; its secret store can be recovered
			// with the shares of its seal.
			m.logger.Warn("the backup does not include the key of the secret store", "backup_id", record.ID, "error", err)
			record.MissingKeys = append(record.MissingKeys, &structs.BackupMissingKey{
				KeyID: structs.BackupObjectSecretStoreKey, NeededFor: "the secret store"})
		}
	}

	var consulKV []byte
	if m.deps.ConsulKV != nil {
		var err error
		if consulKV, err = m.deps.ConsulKV(ctx); err != nil {
			return fmt.Errorf("failed to export the Consul KV: %w", err)
		}
	}

	// Upload to every destination in parallel; one failing destination does
	// not stop the others.
	statuses := make([]*structs.BackupDestinationStatus, len(dests))
	uploadErrs := make([]error, len(dests))
	var wg sync.WaitGroup
	for i, d := range dests {
		wg.Go(func() {
			uploadErrs[i] = panics.Pass(m.logger, "backup", func() (err error) {
				statuses[i], err = m.upload(ctx, cfg, d, record, snap, keyring, coreKey, consulKV)
				return err
			})
			if statuses[i] == nil { // it panicked
				statuses[i] = &structs.BackupDestinationStatus{
					Name:     d.Name(),
					Location: d.Location(record.Path + "/"),
					Status:   structs.BackupDestinationStatusFailed,
					Error:    uploadErrs[i].Error(),
				}
			}
		})
	}
	wg.Wait()
	record.Destinations = statuses
	record.CompletedAt = time.Now().UTC()

	// The manifest makes the backup visible in the store; write it last.
	key, _ := m.signingKeys()
	record.SignedBy = key.keyID()
	for i, st := range statuses {
		if st.Status != structs.BackupDestinationStatusVerified {
			continue
		}
		uploadErrs[i] = panics.Pass(m.logger, "backup", func() error {
			if key != nil {
				if err := key.writeSignature(ctx, dests[i], record, NewManifest(record, st)); err != nil {
					return err
				}
			}
			return m.writeManifest(ctx, dests[i], record, st, true)
		})
		if err := uploadErrs[i]; err != nil {
			st.Status = structs.BackupDestinationStatusFailed
			st.Error = err.Error()
		}
	}

	var verified int
	var errs []string
	for i, st := range statuses {
		if st.Status == structs.BackupDestinationStatusVerified {
			verified++
			continue
		}
		errs = append(errs, fmt.Sprintf("%s: %s", st.Name, st.Error))
		// Remove what was uploaded; without a manifest it is not a backup. ctx
		// may have ended: with the leadership, or with the time of the backup.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		if err := dests[i].DeletePrefix(cctx, record.Path+"/"); err != nil {
			m.logger.Warn("failed to clean up a failed backup", "destination", st.Name, "error", err)
		}
		cancel()
	}

	if verified == 0 {
		record.Panicked = slices.ContainsFunc(uploadErrs, func(err error) bool { return errors.Is(err, panics.ErrPass) })
		return errors.New(joinErrors(errs))
	}
	record.Status = structs.BackupStatusComplete
	var problems []string
	if len(errs) > 0 {
		problems = append(problems, "failed destinations: "+joinErrors(errs))
	}
	if len(record.MissingKeys) > 0 {
		problems = append(problems, describeMissingKeys(record.MissingKeys))
	}
	if len(problems) > 0 {
		record.Status = structs.BackupStatusPartial
		record.StatusDescription = joinErrors(problems)
	}
	return nil
}

// rootKeys returns the keyring object of a backup, the IDs of its keys, and the keys that
// the state needs and this server does not have.
func (m *Manager) rootKeys() ([]byte, []string, []*structs.BackupMissingKey, error) {
	keys, err := m.deps.Keyring()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to read the keyring: %w", err)
	}
	keyring, err := EncodeKeyring(keys)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to read the keyring: %w", err)
	}
	ids := make([]string, 0, len(keys))
	for _, k := range keys {
		ids = append(ids, k.Meta.KeyID)
	}
	slices.Sort(ids)
	missing, err := missingRootKeys(m.deps.State(), ids)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to look for missing keys: %w", err)
	}
	return keyring, ids, missing, nil
}

// finish writes the record of a backup to Raft, counts the outcome per
// destination and applies the retention, but not for the backup before a
// restore: that one must not cost any other. A failed backup is recorded and
// returned with its error.
func (m *Manager) finish(ctx context.Context, cfg *Config, dests []Destination, record *structs.BackupRecord) (*structs.BackupRecord, error) {
	for _, st := range record.Destinations {
		labels := []metrics.Label{{Name: "destination", Value: st.Name}}
		if st.Status == structs.BackupDestinationStatusVerified {
			m.failures[st.Name] = 0
			if obj := st.Objects[structs.BackupObjectState]; obj != nil {
				metrics.SetGaugeWithLabels([]string{"server", "backup", "size_bytes"}, float32(obj.Size), labels)
			}
			metrics.SetGaugeWithLabels([]string{"server", "backup", "duration_seconds"}, float32(st.Duration.Seconds()), labels)
			continue
		}
		metrics.IncrCounterWithLabels([]string{"server", "backup", "failures_total"}, 1, labels)
		m.failures[st.Name]++
		if m.failures[st.Name] >= 3 {
			m.logger.Error("backups to destination keep failing", "destination", st.Name,
				"consecutive_failures", m.failures[st.Name])
		}
	}
	if record.Status == structs.BackupStatusFailed {
		_, err := m.finishFailed(record, errors.New(record.StatusDescription))
		// While the stores are down only failed backups come.
		pctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
		defer cancel()
		if perr := m.prune(pctx, cfg, dests, true); perr != nil {
			m.logger.Warn("retention of the failed backups failed", "error", perr)
		}
		return record, err
	}

	if record.SignedBy == "" {
		if records, err := m.deps.State().BackupsList(nil); err == nil && signedLately(records, time.Now()) != nil {
			m.logger.Warn("the backup is not signed, but others are: this server has no signing key", "backup_id", record.ID)
		}
	}
	if _, err := m.upsert(record); err != nil {
		return nil, fmt.Errorf("backup %s was uploaded but could not be recorded: %w", record.ID, err)
	}
	if record.Whole() {
		metrics.SetGauge([]string{"server", "backup", "last_success_age_seconds"}, 0)
	} else {
		metrics.IncrCounterWithLabels([]string{"server", "backup", "failures_total"}, 1,
			[]metrics.Label{{Name: "destination", Value: "all"}})
		m.logger.Error("a backup lacks keys that its state needs", "backup_id", record.ID, "taken_by", record.TakenBy,
			"problem", describeMissingKeys(record.MissingKeys))
	}
	m.logger.Info("backup completed", "backup_id", record.ID, "status", record.Status, "taken_by", record.TakenBy,
		"destinations", record.VerifiedDestinations(), "duration", record.CompletedAt.Sub(record.StartedAt))

	if record.Trigger == structs.BackupTriggerPreRestore {
		return record, nil
	}
	pctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	if err := m.prune(pctx, cfg, dests, false); err != nil {
		m.logger.Warn("backup retention failed", "error", err)
	}
	return record, nil
}

func joinErrors(errs []string) string {
	var buf bytes.Buffer
	for i, e := range errs {
		if i > 0 {
			buf.WriteString("; ")
		}
		buf.WriteString(e)
	}
	return buf.String()
}

// finishFailed records a failed backup and returns its error.
func (m *Manager) finishFailed(record *structs.BackupRecord, err error) (*structs.BackupRecord, error) {
	record.Status = structs.BackupStatusFailed
	record.StatusDescription = err.Error()
	record.CompletedAt = time.Now().UTC()
	metrics.IncrCounterWithLabels([]string{"server", "backup", "failures_total"}, 1,
		[]metrics.Label{{Name: "destination", Value: "all"}})
	if _, aerr := m.upsert(record); aerr != nil {
		m.logger.Error("failed to record a failed backup", "backup_id", record.ID, "error", aerr)
	}
	return record, fmt.Errorf("backup %s failed: %w", record.ID, err)
}

// upload encrypts and uploads the objects of a backup to a destination and
// verifies them. When that failed the status says so, and the error is returned as well.
func (m *Manager) upload(ctx context.Context, cfg *Config, dest Destination, record *structs.BackupRecord,
	snap Snapshot, keyring, coreKey, consulKV []byte) (*structs.BackupDestinationStatus, error) {

	start := time.Now()
	st := &structs.BackupDestinationStatus{
		Name:     dest.Name(),
		Location: dest.Location(record.Path + "/"),
		Objects:  make(map[string]*structs.BackupObject),
	}
	fail := func(err error) (*structs.BackupDestinationStatus, error) {
		st.Status = structs.BackupDestinationStatusFailed
		st.Error = err.Error()
		st.Duration = time.Since(start)
		m.logger.Warn("backup upload failed", "backup_id", record.ID, "destination", st.Name, "error", err)
		return st, err
	}

	enc, err := NewEncryptor(cfg.EncryptionFor(cfg.Destination(dest.Name())))
	if err != nil {
		return fail(err)
	}
	st.EncryptionMode = enc.Mode()
	st.RecipientsFingerprint = enc.Fingerprint()

	r, err := snap.NewReader()
	if err != nil {
		return fail(err)
	}
	obj, err := putEncrypted(ctx, m.logger, dest, path.Join(record.Path, StateKey), r, enc, cfg.VerifyChecksum)
	if err != nil {
		return fail(err)
	}
	obj.Key = StateKey
	st.Objects[structs.BackupObjectState] = obj

	if keyring != nil {
		obj, err := putEncrypted(ctx, m.logger, dest, path.Join(record.Path, KeyringKey), bytes.NewReader(keyring), enc, cfg.VerifyChecksum)
		if err != nil {
			return fail(err)
		}
		obj.Key = KeyringKey
		st.Objects[structs.BackupObjectKeyring] = obj
	}
	if coreKey != nil {
		obj, err := putEncrypted(ctx, m.logger, dest, path.Join(record.Path, SecretStoreKeyKey), bytes.NewReader(coreKey), enc, cfg.VerifyChecksum)
		if err != nil {
			return fail(err)
		}
		obj.Key = SecretStoreKeyKey
		st.Objects[structs.BackupObjectSecretStoreKey] = obj
	}
	if consulKV != nil {
		obj, err := putEncrypted(ctx, m.logger, dest, path.Join(record.Path, ConsulKVKey), bytes.NewReader(consulKV), enc, cfg.VerifyChecksum)
		if err != nil {
			return fail(err)
		}
		obj.Key = ConsulKVKey
		st.Objects[structs.BackupObjectConsulKV] = obj
	}

	st.Status = structs.BackupDestinationStatusVerified
	st.Duration = time.Since(start)
	return st, nil
}

type countingWriter struct{ n int64 }

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

// putEncrypted streams src through the encryptor into a multipart upload,
// then verifies the stored size (and with verify, the SHA-256 of a fresh
// download). Memory use is bounded by the part buffers.
func putEncrypted(ctx context.Context, logger hclog.Logger, dest Destination, key string, src io.Reader, enc Encryptor, verify bool) (*structs.BackupObject, error) {
	pr, pw := io.Pipe()
	hash := sha256.New()
	counter := &countingWriter{}
	done := make(chan error, 1)
	go func() {
		err := panics.Pass(logger, "backup", func() error {
			w, err := enc.Encrypt(io.MultiWriter(pw, hash, counter))
			if err != nil {
				return err
			}
			if _, err := io.Copy(w, src); err != nil {
				return err
			}
			return w.Close()
		})
		pw.CloseWithError(err)
		done <- err
	}()

	defer pr.Close() // also when Put panics, or the encryption would wait for ever
	putErr := dest.Put(ctx, key, pr, -1, "application/octet-stream")
	pr.CloseWithError(errors.New("upload aborted"))
	encErr := <-done
	if putErr != nil && !errors.Is(encErr, panics.ErrPass) {
		return nil, putErr
	}
	if encErr != nil {
		return nil, fmt.Errorf("failed to encrypt %s: %w", key, encErr)
	}

	obj := &structs.BackupObject{Size: counter.n, SHA256: hex.EncodeToString(hash.Sum(nil))}
	size, err := dest.Size(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("failed to verify %s: %w", key, err)
	}
	if size != obj.Size {
		return nil, fmt.Errorf("verification of %s failed: stored size %d, uploaded %d", dest.Location(key), size, obj.Size)
	}
	if verify {
		rc, err := dest.Get(ctx, key)
		if err != nil {
			return nil, fmt.Errorf("failed to verify %s: %w", key, err)
		}
		h := sha256.New()
		_, err = io.Copy(h, rc)
		rc.Close()
		if err != nil {
			return nil, fmt.Errorf("failed to verify %s: %w", key, err)
		}
		if sum := hex.EncodeToString(h.Sum(nil)); sum != obj.SHA256 {
			return nil, fmt.Errorf("verification of %s failed: checksum mismatch", dest.Location(key))
		}
	}
	return obj, nil
}

// writeManifest writes the manifest of a backup, and with latest the
// latest.json pointer, to a destination.
func (m *Manager) writeManifest(ctx context.Context, dest Destination, record *structs.BackupRecord,
	st *structs.BackupDestinationStatus, latest bool) error {

	buf, err := json.MarshalIndent(NewManifest(record, st), "", "  ")
	if err != nil {
		return err
	}
	if err := dest.Put(ctx, path.Join(record.Path, ManifestKey), bytes.NewReader(buf), int64(len(buf)), "application/json"); err != nil {
		return err
	}
	if !latest {
		return nil
	}
	return putLatest(ctx, dest, record)
}

// putLatest writes the pointer that makes a backup the latest one of a destination.
func putLatest(ctx context.Context, dest Destination, record *structs.BackupRecord) error {
	buf, err := json.MarshalIndent(&Latest{ID: record.ID, Path: record.Path + "/", CreatedAt: record.CompletedAt}, "", "  ")
	if err != nil {
		return err
	}
	return dest.Put(ctx, LatestKey, bytes.NewReader(buf), int64(len(buf)), "application/json")
}

// ErrNoRecord is returned for a backup that has no record, or is being deleted.
var ErrNoRecord = errors.New("backup not found")

// recordToChange returns a copy of the current record of a backup that is not being
// deleted. m.recordsLock must be held until the record is written.
func (m *Manager) recordToChange(id string) (*structs.BackupRecord, error) {
	record, err := m.deps.State().BackupByID(nil, id)
	if err != nil {
		return nil, err
	}
	if record == nil || record.Status == structs.BackupStatusDeleting {
		return nil, fmt.Errorf("%w: %s", ErrNoRecord, id)
	}
	return record.Copy(), nil
}

// upsert writes the record of a backup to Raft.
func (m *Manager) upsert(record *structs.BackupRecord) (uint64, error) {
	return m.deps.Apply(structs.BackupUpsertRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.BackupUpsertRequest{Backups: []*structs.BackupRecord{record}})
}

// Update changes the record of a backup (pin, labels) in Raft, and the manifests of the
// backup. change gets the current record.
func (m *Manager) Update(id string, change func(*structs.BackupRecord) error) (*structs.BackupRecord, error) {
	ctx, err := m.leaderContext()
	if err != nil {
		return nil, err
	}
	record, err := m.updateRecord(id, change)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	m.manifestLock.Lock()
	defer m.manifestLock.Unlock()
	// A deletion that came first leaves no manifest, and another change its own.
	current, err := m.deps.State().BackupByID(nil, id)
	if err != nil || current == nil || current.Status == structs.BackupStatusDeleting {
		return record, err
	}
	for _, st := range current.Destinations {
		if st.Status != structs.BackupDestinationStatusVerified {
			continue
		}
		dest, err := m.Destination(st.Name)
		if err != nil {
			m.logger.Warn("can't update the manifest of a backup", "backup_id", id, "destination", st.Name, "error", err)
			continue
		}
		if err := m.writeManifest(ctx, dest, current, st, false); err != nil {
			m.logger.Warn("failed to update the manifest of a backup", "backup_id", id, "destination", st.Name, "error", err)
		}
	}
	return record, nil
}

func (m *Manager) updateRecord(id string, change func(*structs.BackupRecord) error) (*structs.BackupRecord, error) {
	m.recordsLock.Lock()
	defer m.recordsLock.Unlock()
	record, err := m.recordToChange(id)
	if err != nil {
		return nil, err
	}
	if err := change(record); err != nil {
		return nil, err
	}
	index, err := m.upsert(record)
	if err != nil {
		return nil, err
	}
	record.ModifyIndex = index
	return record, nil
}

// Delete deletes the objects of a backup on the destinations that allow
// pruning, then its record. The record stays if an object can't be deleted,
// and the retention tries it again. A backup that must stay is refused with a
// ProtectedError or an InUseError.
func (m *Manager) Delete(id string) (uint64, error) {
	ctx, err := m.leaderContext()
	if err != nil {
		return 0, err
	}
	cfg, dests, err := m.configAndDestinations()
	if err != nil {
		return 0, err
	}
	m.runLock.Lock()
	defer m.runLock.Unlock()
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	return m.deleteLocked(ctx, cfg, dests, id, true)
}

// deleteLocked deletes a backup. First its record says so: from then on nobody uses the
// backup, and when the deletion stops half way, the next one goes on with it.
func (m *Manager) deleteLocked(ctx context.Context, cfg *Config, dests []Destination, id string, manual bool) (uint64, error) {
	record, targets, err := m.startDeletion(ctx, cfg, dests, id, manual)
	if err != nil {
		return 0, err
	}
	failed := record.Status == structs.BackupStatusFailed
	m.manifestLock.Lock()
	defer m.manifestLock.Unlock()
	for _, d := range targets {
		err := d.DeletePrefix(ctx, record.Path+"/")
		if err != nil && failed {
			// Its objects were removed when it failed. The next leader removes what was not
			// (see removeUnfinished), and the records do not grow while the store is down.
			m.logger.Warn("failed to delete the objects of a failed backup", "backup_id", record.ID, "destination", d.Name(), "error", err)
		} else if err != nil {
			return 0, fmt.Errorf("failed to delete backup %s from %s: %w", record.ID, d.Name(), err)
		}
	}
	return m.deps.Apply(structs.BackupDeleteRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.BackupDeleteRequest{IDs: []string{record.ID}})
}

// startDeletion marks a backup as one that is being deleted, unless it must stay, and
// returns the destinations to delete it from: those that allow pruning.
func (m *Manager) startDeletion(ctx context.Context, cfg *Config, dests []Destination, id string, manual bool) (*structs.BackupRecord, []Destination, error) {
	m.recordsLock.Lock()
	defer m.recordsLock.Unlock()
	records, err := m.deps.State().BackupsList(nil)
	if err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(records, func(r *structs.BackupRecord) bool { return r.ID == id })
	if i < 0 {
		return nil, nil, fmt.Errorf("%w: %s", ErrNoRecord, id)
	}
	record := records[i].Copy()

	// Never delete outside the backup's own folder.
	expected, err := PathFor(record.ID)
	if err != nil || record.Path != expected {
		return nil, nil, fmt.Errorf("backup %s has an unexpected path %q", record.ID, record.Path)
	}
	started := record.Status == structs.BackupStatusDeleting
	if !started {
		// The retention looked at older records: the pin can be new.
		if manual || record.Pinned {
			if err := CanDelete(record, records, cfg.Retention, time.Now()); err != nil {
				return nil, nil, err
			}
		}
		if err := m.checkUnused(record.ID); err != nil {
			return nil, nil, err
		}
	}

	var targets []Destination
	for _, st := range record.Destinations {
		dcfg := cfg.Destination(st.Name)
		i := slices.IndexFunc(dests, func(d Destination) bool { return d.Name() == st.Name })
		if dcfg == nil || !dcfg.Prune || i < 0 {
			continue
		}
		if !started && st.Status == structs.BackupDestinationStatusVerified {
			if missing, err := m.missingOnShared(ctx, dests[i], record, manual); err != nil {
				return nil, nil, fmt.Errorf("failed to delete backup %s from %s: %w", record.ID, st.Name, err)
			} else if missing {
				continue
			}
		}
		targets = append(targets, dests[i])
	}
	// A failed one is no backup that anybody could use.
	if record.Usable() {
		record.Status = structs.BackupStatusDeleting
		if _, err := m.upsert(record); err != nil {
			return nil, nil, err
		}
	}
	return record, targets, nil
}

// missingOnShared reports whether a backup that its record lists on a directory
// destination is not there. That is an error for the retention (the directory may not be
// shared by the servers, see sharedStorageHint); a manual deletion removes the record with
// a warning.
func (m *Manager) missingOnShared(ctx context.Context, dest Destination, record *structs.BackupRecord, manual bool) (bool, error) {
	d, ok := dest.(*dirDestination)
	if !ok {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, lookTimeout)
	defer cancel()
	found, err := d.exists(ctx, record.Path)
	if err != nil || found {
		return false, err
	}
	if !manual {
		return true, errors.New(sharedStorageHint(d, record))
	}
	m.logger.Warn("deleting the record of a backup missing on a directory destination",
		"backup_id", record.ID, "destination", d.name, "error", sharedStorageHint(d, record))
	return true, nil
}

// prune deletes the backups the retention expires, and those whose deletion was stopped.
// Only the leader of the region deletes, and only within its own prefix. With onlyFailed the
// records of failed backups are deleted, and nothing else.
func (m *Manager) prune(ctx context.Context, cfg *Config, dests []Destination, onlyFailed bool) error {
	records, err := m.deps.State().BackupsList(nil)
	if err != nil {
		return err
	}
	var errs []string
	for _, record := range Expired(records, cfg.Retention, time.Now()) {
		if onlyFailed && record.Status != structs.BackupStatusFailed {
			continue
		}
		var inUse *InUseError
		var protected *ProtectedError
		_, err := m.deleteLocked(ctx, cfg, dests, record.ID, false)
		switch {
		case errors.Is(err, ErrNoRecord):
		case errors.As(err, &inUse), errors.As(err, &protected):
			m.logger.Info("backup kept by the retention", "backup_id", record.ID, "reason", err.Error())
		case err != nil:
			errs = append(errs, err.Error())
		default:
			m.logger.Info("backup expired by retention", "backup_id", record.ID)
		}
	}
	if len(errs) > 0 {
		return errors.New(joinErrors(errs))
	}
	return nil
}

// ReadDestination picks the destination to read a backup from: the named
// one, or the first one the backup was verified on.
func (m *Manager) ReadDestination(record *structs.BackupRecord, name string) (Destination, *structs.BackupDestinationStatus, error) {
	for _, st := range record.Destinations {
		if st.Status != structs.BackupDestinationStatusVerified || (name != "" && st.Name != name) {
			continue
		}
		dest, err := m.Destination(st.Name)
		if err != nil {
			if name != "" {
				return nil, nil, err
			}
			continue
		}
		return dest, st, nil
	}
	if name != "" {
		return nil, nil, fmt.Errorf("backup %s is not available on destination %q", record.ID, name)
	}
	return nil, nil, fmt.Errorf("backup %s is not available on any configured destination", record.ID)
}

// LoadRecord reads the manifest of a backup that is not in the
// backup_status table from a destination (the first one by default).
func (m *Manager) LoadRecord(ctx context.Context, id, destName string) (*structs.BackupRecord, error) {
	if _, err := PathFor(id); err != nil {
		return nil, err
	}
	cfg, _, err := m.configAndDestinations()
	if err != nil {
		return nil, err
	}
	_, trusted := m.signingKeys()
	names := cfg.DestinationNames()
	if destName != "" {
		names = []string{destName}
	}
	// A store that is down does not hide the backup on another one.
	var errs []error
	for _, name := range names {
		dest, err := m.Destination(name)
		if err != nil {
			return nil, err
		}
		record, err := ReadRecord(ctx, dest, id, trusted)
		if err == nil {
			return record, nil
		}
		if !errors.Is(err, ErrNotFound) {
			errs = append(errs, fmt.Errorf("destination %q: %w", name, err))
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return nil, fmt.Errorf("backup %s not found", id)
}

// ReadRecord reads the manifest of a backup from a destination and returns
// the backup record it describes. A missing manifest is ErrNotFound. With
// trusted keys, one of them must have signed the manifest.
func ReadRecord(ctx context.Context, dest Destination, id string, trusted []*admission.TrustedKey) (*structs.BackupRecord, error) {
	backupPath, err := PathFor(id)
	if err != nil {
		return nil, err
	}
	rc, err := dest.Get(ctx, path.Join(backupPath, ManifestKey))
	if err != nil {
		return nil, err
	}
	var manifest Manifest
	err = json.NewDecoder(io.LimitReader(rc, 1<<20)).Decode(&manifest)
	rc.Close()
	if err != nil {
		return nil, fmt.Errorf("invalid manifest of backup %s: %w", id, err)
	}
	if err := manifest.check(id); err != nil {
		return nil, err
	}
	record := manifest.Record(dest, backupPath)
	if len(trusted) > 0 {
		if record.SignedBy, err = checkSignature(ctx, dest, &manifest, trusted); err != nil {
			return nil, err
		}
	}
	return record, nil
}

// ReadLatest reads the latest.json pointer of a destination and returns
// the ID of the most recent successful backup.
func ReadLatest(ctx context.Context, dest Destination) (string, error) {
	rc, err := dest.Get(ctx, LatestKey)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	var latest Latest
	if err := json.NewDecoder(io.LimitReader(rc, 1<<20)).Decode(&latest); err != nil {
		return "", fmt.Errorf("invalid %s: %w", LatestKey, err)
	}
	if _, _, err := ParseID(latest.ID); err != nil {
		return "", err
	}
	return latest.ID, nil
}

// Open returns the decrypted content of a backup object. The SHA-256 of the
// stored object is checked against the record when the content has been
// read to the end; a mismatch is returned instead of io.EOF.
func (m *Manager) Open(ctx context.Context, record *structs.BackupRecord, destName, object string, ids Identities) (io.ReadCloser, error) {
	dest, st, err := m.ReadDestination(record, destName)
	if err != nil {
		return nil, err
	}
	return OpenObject(ctx, dest, record, st, object, ids)
}

// OpenObject returns the decrypted content of an object of a backup on a
// destination, as Manager.Open. st is the status of the backup on the
// destination, which lists its objects and their checksums.
func OpenObject(ctx context.Context, dest Destination, record *structs.BackupRecord,
	st *structs.BackupDestinationStatus, object string, ids Identities) (io.ReadCloser, error) {

	obj := st.Objects[object]
	if obj == nil {
		return nil, fmt.Errorf("backup %s has no %s object: %w", record.ID, object, ErrNotFound)
	}
	raw, err := dest.Get(ctx, path.Join(record.Path, obj.Key))
	if err != nil {
		return nil, missingError(ctx, dest, record, err)
	}
	hash := sha256.New()
	counter := &countingWriter{}
	tee := io.TeeReader(raw, io.MultiWriter(hash, counter))
	plain, err := ids.decrypt(tee)
	if err != nil {
		raw.Close()
		return nil, err
	}
	return &verifyingReader{plain: plain, tee: tee, raw: raw, hash: hash, counter: counter, obj: obj}, nil
}

type verifyingReader struct {
	plain   io.Reader
	tee     io.Reader
	raw     io.ReadCloser
	hash    interface{ Sum([]byte) []byte }
	counter *countingWriter
	obj     *structs.BackupObject
}

func (v *verifyingReader) Read(p []byte) (int, error) {
	n, err := v.plain.Read(p)
	if err != io.EOF {
		return n, err
	}
	// Read any trailing bytes so the checksum covers the whole object.
	if _, derr := io.Copy(io.Discard, v.tee); derr != nil {
		return n, derr
	}
	if v.obj.SHA256 != "" && hex.EncodeToString(v.hash.Sum(nil)) != v.obj.SHA256 {
		return n, errors.New("backup object checksum mismatch")
	}
	if v.obj.Size > 0 && v.counter.n != v.obj.Size {
		return n, errors.New("backup object size mismatch")
	}
	return n, io.EOF
}

func (v *verifyingReader) Close() error {
	return v.raw.Close()
}

// PresignURL returns a pre-signed download URL of a backup object. Without
// a destination name it picks the first destination the backup was verified
// on that can sign URLs: directory destinations can't (ErrNoDownloadURL).
func (m *Manager) PresignURL(ctx context.Context, record *structs.BackupRecord, destName, object string, expiry time.Duration) (string, error) {
	dest, st, err := m.ReadDestination(record, destName)
	if err != nil {
		return "", err
	}
	if _, ok := dest.(*dirDestination); ok && destName == "" {
		for _, s := range record.Destinations {
			if s.Status != structs.BackupDestinationStatusVerified {
				continue
			}
			if d, err := m.Destination(s.Name); err == nil {
				if _, isDir := d.(*dirDestination); !isDir {
					dest, st = d, s
					break
				}
			}
		}
	}
	key := ManifestKey
	if object != structs.BackupObjectManifest {
		obj := st.Objects[object]
		if obj == nil {
			return "", fmt.Errorf("backup %s has no %s object", record.ID, object)
		}
		key = obj.Key
	}
	return dest.PresignGet(ctx, path.Join(record.Path, key), expiry)
}

// EncodeKeyring serializes root keys into the (unencrypted) keyring object
// content: gzip-compressed JSON.
func EncodeKeyring(keys []*structs.RootKey) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(zw).Encode(keys); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// secretStoreKeyVersion is the version of the secret store key object.
const secretStoreKeyVersion = 1

// secretStoreKeyObject is the (unencrypted) content of the secret store key
// object: JSON with the key of the secret store core.
type secretStoreKeyObject struct {
	Version int    `json:"norca_secret_store_key"`
	CoreKey []byte `json:"core_key"`
}

// EncodeSecretStoreKey serializes the key of the secret store core into the
// content of the secret store key object.
func EncodeSecretStoreKey(key []byte) ([]byte, error) {
	return json.Marshal(&secretStoreKeyObject{Version: secretStoreKeyVersion, CoreKey: key})
}

// DecodeSecretStoreKey parses the secret store key object content.
func DecodeSecretStoreKey(r io.Reader) ([]byte, error) {
	var obj secretStoreKeyObject
	if err := json.NewDecoder(io.LimitReader(r, 64<<10)).Decode(&obj); err != nil {
		return nil, fmt.Errorf("invalid secret store key object: %w", err)
	}
	if obj.Version != secretStoreKeyVersion || len(obj.CoreKey) == 0 {
		return nil, fmt.Errorf("invalid secret store key object (version %d)", obj.Version)
	}
	// Read to the end so the caller's checksum covers the whole object.
	if _, err := io.Copy(io.Discard, r); err != nil {
		return nil, err
	}
	return obj.CoreKey, nil
}

// DecodeKeyring parses the keyring object content.
func DecodeKeyring(r io.Reader) ([]*structs.RootKey, error) {
	zr, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("invalid keyring object: %w", err)
	}
	defer zr.Close()
	var keys []*structs.RootKey
	if err := json.NewDecoder(zr).Decode(&keys); err != nil {
		return nil, fmt.Errorf("invalid keyring object: %w", err)
	}
	// Read to the end so the caller's checksum covers the whole object.
	if _, err := io.Copy(io.Discard, zr); err != nil {
		return nil, err
	}
	return keys, nil
}

// Summarize counts the objects of a state store for the manifest. The
// counts are read at about the Raft index of the snapshot.
func Summarize(store *state.StateStore) map[string]int {
	ws := memdb.NewWatchSet()
	count := func(iter memdb.ResultIterator, err error) int {
		if err != nil {
			return 0
		}
		n := 0
		for raw := iter.Next(); raw != nil; raw = iter.Next() {
			n++
		}
		return n
	}
	return map[string]int{
		"namespaces":   count(store.Namespaces(ws)),
		"jobs":         count(store.Jobs(ws)),
		"job_versions": count(store.JobVersions(ws)),
		"variables":    count(store.Variables(ws)),
		"acl_policies": count(store.ACLPolicies(ws)),
		"acl_roles":    count(store.GetACLRoles(ws)),
		"deployments":  count(store.Deployments(ws, state.SortDefault)),
		"allocations":  count(store.Allocs(ws, state.SortDefault)),
	}
}
