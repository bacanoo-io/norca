// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"hash/fnv"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/cronexpr"
)

// RegionOffset returns the offset of a region's scheduled times, in
// [0, jitter). It is stable, so a region always backs up at the same
// minutes, and differs between regions sharing a store.
func RegionOffset(region string, jitter time.Duration) time.Duration {
	if jitter <= 0 {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(region))
	return time.Duration(h.Sum64() % uint64(jitter))
}

// NextScheduled returns the first scheduled time strictly after t. Interval
// slots are aligned to the Unix epoch; cron schedules are evaluated in UTC.
// Both are shifted by the offset.
func (c *Config) NextScheduled(t time.Time, offset time.Duration) time.Time {
	base := t.Add(-offset).UTC()
	if c.Schedule != "" {
		expr, err := cronexpr.Parse(c.Schedule)
		if err != nil {
			return time.Time{}
		}
		next := expr.Next(base)
		if next.IsZero() {
			return next
		}
		return next.Add(offset)
	}
	interval := c.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	n := base.UnixNano() / int64(interval)
	return time.Unix(0, (n+1)*int64(interval)).UTC().Add(offset)
}

// period returns the time between two scheduled backups around t.
func (c *Config) period(t time.Time, offset time.Duration) time.Duration {
	if c.Schedule == "" {
		return c.Interval
	}
	next := c.NextScheduled(t, offset)
	if next.IsZero() {
		return 0
	}
	after := c.NextScheduled(next, offset)
	if after.IsZero() {
		return 0
	}
	return after.Sub(next)
}

// maxClockSkew is how far the clocks of two servers may differ.
const maxClockSkew = time.Minute

// isDatedAhead reports whether the time of a backup is still to come: the clock of the
// leader that took it was ahead. The time says nothing then about when the next backup is
// due, or which one is the newest.
func isDatedAhead(b *structs.BackupRecord, now time.Time) bool {
	return b.StartedAt.After(now.Add(maxClockSkew))
}

// scheduleState is the state of the schedule derived from the records of
// the scheduled backups.
type scheduleState struct {
	// lastTaken is the last backup that is usable, lastSuccess the last one that lacks no key,
	// lastFailed the last one that is not usable.
	lastTaken   *structs.BackupRecord
	lastSuccess *structs.BackupRecord
	lastFailed  *structs.BackupRecord
	due         time.Time

	// datedAhead is the newest backup that does not count, see isDatedAhead.
	datedAhead *structs.BackupRecord
}

// schedule computes when the next scheduled backup is due. Only scheduled
// backups count: the next one follows the slot of the last successful one,
// so a new leader neither repeats nor skips a slot. Without any successful
// scheduled backup the first one is due immediately. A failed attempt is
// retried after RetryInterval, but one that panicked only at the next time of
// the schedule. A zero due time means that the schedule (a
// cron expression) has no time after the last successful backup: no backup
// is due any more.
//
// A backup that lacks a key (see BackupRecord.Whole) takes its slot too: the
// server will not have the key a moment later either. For the status it is no
// success. A backup whose time is still to come does not count: the schedule
// would wait for that time.
func (c *Config) schedule(records []*structs.BackupRecord, region string, now time.Time) scheduleState {
	var st scheduleState
	for _, b := range records {
		if b.Trigger != structs.BackupTriggerSchedule || b.Status == structs.BackupStatusDeleting {
			continue
		}
		if isDatedAhead(b, now) {
			if st.datedAhead == nil || b.StartedAt.After(st.datedAhead.StartedAt) {
				st.datedAhead = b
			}
			continue
		}
		if b.Usable() {
			if st.lastTaken == nil || b.StartedAt.After(st.lastTaken.StartedAt) {
				st.lastTaken = b
			}
			if b.Whole() && (st.lastSuccess == nil || b.StartedAt.After(st.lastSuccess.StartedAt)) {
				st.lastSuccess = b
			}
		} else if st.lastFailed == nil || b.StartedAt.After(st.lastFailed.StartedAt) {
			st.lastFailed = b
		}
	}

	offset := RegionOffset(region, c.Jitter)
	if st.lastTaken == nil {
		st.due = now
	} else {
		st.due = c.NextScheduled(st.lastTaken.StartedAt, offset)
		if st.due.IsZero() {
			return st
		}
	}
	if st.lastFailed != nil && (st.lastTaken == nil || st.lastFailed.StartedAt.After(st.lastTaken.StartedAt)) {
		if st.lastFailed.Panicked {
			st.due = c.NextScheduled(st.lastFailed.StartedAt, offset)
			return st
		}
		if retry := st.lastFailed.StartedAt.Add(c.RetryInterval); retry.After(st.due) {
			st.due = retry
		}
	}
	return st
}

// signedLately returns the newest signed backup of the last days, or nil. A server without a
// signing key takes it as a sign that it lacks the key that others have. After some time
// without the key it counts as wanted.
func signedLately(records []*structs.BackupRecord, now time.Time) *structs.BackupRecord {
	const lately = 30 * 24 * time.Hour
	var last *structs.BackupRecord
	for _, b := range records {
		if b.Usable() && b.SignedBy != "" && now.Sub(b.StartedAt) < lately && (last == nil || b.StartedAt.After(last.StartedAt)) {
			last = b
		}
	}
	return last
}

// ScheduleStatus returns the state of the schedule for the API.
func (c *Config) ScheduleStatus(records []*structs.BackupRecord, region string, now time.Time) *structs.BackupScheduleStatus {
	status := &structs.BackupScheduleStatus{
		Enabled:      c.Enabled && c.Configured(),
		Schedule:     c.Schedule,
		Destinations: c.DestinationNames(),
	}
	if c.Schedule == "" {
		status.Interval = c.Interval
	}

	st := c.schedule(records, region, now)
	if st.lastSuccess != nil {
		status.LastSuccess = st.lastSuccess.CompletedAt
		status.LastSuccessID = st.lastSuccess.ID
	}
	if st.lastTaken != nil {
		status.LastAttempt = st.lastTaken.StartedAt
		if !st.lastTaken.Whole() {
			status.LastError = st.lastTaken.StatusDescription
			status.MissingKeys = st.lastTaken.MissingKeys
		}
	}
	if st.lastFailed != nil && st.lastFailed.StartedAt.After(status.LastAttempt) {
		status.LastAttempt = st.lastFailed.StartedAt
		status.LastError = st.lastFailed.StatusDescription
	}
	if st.datedAhead != nil {
		status.DatedAheadID = st.datedAhead.ID
	}
	if c.Signing == nil || c.Signing.KeyFile == "" {
		if signed := signedLately(records, now); signed != nil {
			status.SigningKeyMissing = true
			status.LastSignedID = signed.ID
		}
	}
	if status.Enabled {
		status.NextDue = st.due
		if period := c.period(now, RegionOffset(region, c.Jitter)); period > 0 && st.lastSuccess != nil {
			status.Overdue = now.Sub(st.lastSuccess.CompletedAt) > 2*period
		}
	}
	return status
}
