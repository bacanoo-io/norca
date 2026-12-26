// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package badgerdb

import (
	"errors"
	"fmt"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
)

// gcLoop runs the value log garbage collection once per interval: it
// rewrites value log files while more than half of a file is garbage, and
// stops at the first run that finds nothing to rewrite. With values up to
// 1 MB kept in the LSM tree it rarely has work. The raft log collects after its
// deletions as well (raftbadger).
func (db *DB) gcLoop() {
	defer db.done.Done()
	if db.Opts.InMemory {
		return
	}
	t := time.NewTicker(db.Opts.ValueLogGCInterval)
	defer t.Stop()
	for {
		select {
		case <-db.stop:
			return
		case <-t.C:
		}
		start := time.Now()
		files := db.CollectValueLog()
		db.MeasureSince("vlog_gc", start)
		if files > 0 {
			db.Logger.Debug("value log garbage collection", "rewritten_files", files, "duration", time.Since(start))
		}
	}
}

// CollectValueLog rewrites value log files while more than half of a file is
// known to be garbage, and returns how many it was. It ends early when the
// database is being closed.
func (db *DB) CollectValueLog() (files int) {
	db.gcLock.Lock()
	defer db.gcLock.Unlock()
	for {
		select {
		case <-db.stop:
			return files
		default:
		}
		if err := db.DB.RunValueLogGC(0.5); err != nil {
			if !errors.Is(err, badger.ErrNoRewrite) && !errors.Is(err, badger.ErrRejected) {
				db.Logger.Warn("value log garbage collection failed", "error", err)
			}
			return files
		}
		files++
	}
}

// metricsLoop reports the shape of the LSM tree every 10 seconds; level 0
// close to NumLevelZeroTablesStall means writes are about to stall.
func (db *DB) metricsLoop() {
	defer db.done.Done()
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	warned := false
	for {
		select {
		case <-db.stop:
			return
		case <-t.C:
		}
		lsm, vlog := db.DB.Size()
		db.gauge("lsm_bytes", float32(lsm))
		db.gauge("vlog_bytes", float32(vlog))
		l0 := 0
		for _, l := range db.DB.Levels() {
			db.gauge(fmt.Sprintf("level%d_tables", l.Level), float32(l.NumTables))
			if l.Level == 0 {
				l0 = l.NumTables
			}
		}
		// warn once per approach to the stall threshold
		near := l0 >= db.Opts.NumLevelZeroTablesStall*3/4
		if near && !warned {
			db.Logger.Warn("level 0 is close to the write stall threshold",
				"level0_tables", l0, "stall_at", db.Opts.NumLevelZeroTablesStall)
		}
		warned = near
	}
}

func (db *DB) gauge(name string, v float32) {
	metrics.SetGauge([]string{"badger", db.Opts.MetricsName, name}, v)
}

// MeasureSince records the time since start as norca.badger.<name>.<metric>.
func (db *DB) MeasureSince(name string, start time.Time) {
	metrics.MeasureSince([]string{"badger", db.Opts.MetricsName, name}, start)
}

// badgerLogger passes Badger's log lines to hclog; its info lines (every
// compaction and flush) are logged at debug level.
type badgerLogger struct{ l hclog.Logger }

// The lines are Badger's own messages: logcheck lets them through.
func (b badgerLogger) Errorf(f string, a ...any)   { b.l.Error(trim(fmt.Sprintf(f, a...))) } //logcheck:ignore
func (b badgerLogger) Warningf(f string, a ...any) { b.l.Warn(trim(fmt.Sprintf(f, a...))) }  //logcheck:ignore
func (b badgerLogger) Infof(f string, a ...any)    { b.l.Debug(trim(fmt.Sprintf(f, a...))) } //logcheck:ignore
func (b badgerLogger) Debugf(f string, a ...any)   { b.l.Trace(trim(fmt.Sprintf(f, a...))) } //logcheck:ignore

func trim(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == ' ') {
		s = s[:len(s)-1]
	}
	return s
}
