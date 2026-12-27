// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/version"
	"github.com/shoenig/test/must"
)

func TestCheckRestorable(t *testing.T) {
	ci.Parallel(t)

	record := &structs.BackupRecord{ID: "20261024T140000Z-10", Region: "eu", NorcaVersion: version.NorcaVersion}
	must.NoError(t, CheckRestorable(record, "eu", false))

	// Another region only with allowRegionChange.
	must.ErrorContains(t, CheckRestorable(record, "us", false), `region "eu"`)
	must.NoError(t, CheckRestorable(record, "us", true))

	// A backup of a newer Norca is refused; prereleases of this version and
	// older versions are fine.
	newer := *record
	newer.NorcaVersion = "99.0.0"
	must.ErrorContains(t, CheckRestorable(&newer, "eu", true), "older Norca")
	older := *record
	older.NorcaVersion = "0.0.1"
	must.NoError(t, CheckRestorable(&older, "eu", false))
	dev := *record
	dev.NorcaVersion = version.NorcaVersion + "-dev"
	must.NoError(t, CheckRestorable(&dev, "eu", false))
	invalid := *record
	invalid.NorcaVersion = "not a version"
	must.ErrorContains(t, CheckRestorable(&invalid, "eu", false), "invalid Norca version")

	noVersion := *record
	noVersion.NorcaVersion = ""
	must.ErrorContains(t, CheckRestorable(&noVersion, "eu", true), "does not say which Norca version")

	noRegion := *record
	noRegion.Region = ""
	must.ErrorContains(t, CheckRestorable(&noRegion, "eu", true), "does not say of which region")
}

// A pre-release comes before its version: what a newer candidate, or the final
// version, wrote to the Raft state may be unknown to an older one.
func TestCheckBackupVersion(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		backup, server string
		older          bool
	}{
		{backup: "0.3.0", server: "0.3.0"},
		{backup: "0.3.0-rc.1", server: "0.3.0"},
		{backup: "0.3.0-rc.1", server: "0.3.0-rc.1"},
		{backup: "0.3.0-rc.2", server: "0.3.0-rc.10"},
		{backup: "0.2.9", server: "0.3.0-rc.1"},
		{backup: "0.3.0", server: "0.3.0-rc.1", older: true},
		{backup: "0.3.0-rc.2", server: "0.3.0-rc.1", older: true},
		{backup: "0.4.0-rc.1", server: "0.3.0", older: true},
	} {
		t.Run(tc.backup+" on "+tc.server, func(t *testing.T) {
			err := checkBackupVersion(&structs.BackupRecord{ID: "b", NorcaVersion: tc.backup}, tc.server)
			if !tc.older {
				must.NoError(t, err)
				return
			}
			must.EqError(t, err, "backup b was taken by Norca "+tc.backup+" and can't be restored by the older Norca "+tc.server)
		})
	}
}

func TestConfig_Approval(t *testing.T) {
	ci.Parallel(t)

	cfg := DefaultConfig()
	must.True(t, cfg.RequireApproval)
	must.Eq(t, time.Hour, cfg.ApprovalTTL)
	must.NoError(t, cfg.Validate())

	cfg.RequireApproval = false
	must.ErrorContains(t, cfg.Validate(), "require_approval")
	cfg = DefaultConfig()
	cfg.ApprovalTTL = time.Second
	must.ErrorContains(t, cfg.Validate(), "approval_ttl")
}
