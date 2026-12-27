// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"fmt"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Expired returns the backups that the retention deletes, using the
// grandfather-father-son scheme: the newest backup of each of the last
// KeepHourly hours, KeepDaily days, KeepWeekly ISO weeks and KeepMonthly
// months is kept (in UTC), as well as the MinKeep newest backups and every
// pinned backup. Of the failed backups only the KeepFailed newest records
// are kept. A backup whose deletion was stopped comes first, whatever its age.
//
// Backups whose time is still to come (see isDatedAhead) are kept by the same rules, but on
// their own: they would push out every new one until their time. The rules hold also for the
// backups that lack no key alone: one that lacks a key pushes out none of them.
func Expired(records []*structs.BackupRecord, r *RetentionConfig, now time.Time) []*structs.BackupRecord {
	if r == nil {
		r = DefaultRetention()
	}

	var expired, usable, ahead, failed []*structs.BackupRecord
	for _, b := range records {
		switch {
		case b.Status == structs.BackupStatusDeleting:
			expired = append(expired, b)
		case !b.Usable():
			failed = append(failed, b)
		case isDatedAhead(b, now):
			ahead = append(ahead, b)
		default:
			usable = append(usable, b)
		}
	}

	keep := make(map[string]struct{})
	lacksKey := func(b *structs.BackupRecord) bool { return !b.Whole() }
	for _, group := range [][]*structs.BackupRecord{usable, ahead} {
		keepByAge(group, r, keep)
		keepByAge(slices.DeleteFunc(slices.Clone(group), lacksKey), r, keep)
	}
	for _, b := range slices.Concat(usable, ahead) {
		if _, ok := keep[b.ID]; !ok && !b.Pinned {
			expired = append(expired, b)
		}
	}
	slices.SortStableFunc(failed, newestFirst)
	for i, b := range failed {
		if i >= r.KeepFailed && !b.Pinned {
			expired = append(expired, b)
		}
	}
	return expired
}

func newestFirst(a, b *structs.BackupRecord) int {
	return b.StartedAt.Compare(a.StartedAt)
}

// keepByAge adds the IDs of the backups that MinKeep and the classes keep.
func keepByAge(backups []*structs.BackupRecord, r *RetentionConfig, keep map[string]struct{}) {
	slices.SortStableFunc(backups, newestFirst)
	for _, b := range backups[:min(len(backups), r.MinKeep)] {
		keep[b.ID] = struct{}{}
	}

	classes := []struct {
		count  int
		bucket func(time.Time) string
	}{
		{r.KeepHourly, func(t time.Time) string { return t.Format("2006-01-02T15") }},
		{r.KeepDaily, func(t time.Time) string { return t.Format("2006-01-02") }},
		{r.KeepWeekly, func(t time.Time) string {
			y, w := t.ISOWeek()
			return fmt.Sprintf("%d-W%02d", y, w)
		}},
		{r.KeepMonthly, func(t time.Time) string { return t.Format("2006-01") }},
	}
	for _, class := range classes {
		if class.count <= 0 {
			continue
		}
		seen := make(map[string]struct{})
		for _, b := range backups {
			key := class.bucket(b.StartedAt.UTC())
			if _, ok := seen[key]; ok {
				continue
			}
			if len(seen) == class.count {
				break
			}
			seen[key] = struct{}{}
			keep[b.ID] = struct{}{}
		}
	}
}

// ProtectedError refuses the deletion of a backup that is pinned, or kept by MinKeep.
type ProtectedError struct{ reason string }

func (e *ProtectedError) Error() string { return e.reason }

// CanDelete returns a ProtectedError if a backup may not be deleted manually: pinned
// backups and the MinKeep newest usable backups are protected.
func CanDelete(b *structs.BackupRecord, records []*structs.BackupRecord, r *RetentionConfig, now time.Time) error {
	if b.Pinned {
		return &ProtectedError{fmt.Sprintf("backup %s is pinned; unpin it first", b.ID)}
	}
	if !b.Usable() {
		return nil
	}
	if r == nil {
		r = DefaultRetention()
	}
	var newer int
	for _, o := range records {
		if o.Usable() && o.ID != b.ID && o.StartedAt.After(b.StartedAt) &&
			isDatedAhead(o, now) == isDatedAhead(b, now) && (o.Whole() || !b.Whole()) {
			newer++
		}
	}
	if newer < r.MinKeep {
		return &ProtectedError{fmt.Sprintf("backup %s is one of the %d newest backups kept by min_keep", b.ID, r.MinKeep)}
	}
	return nil
}
