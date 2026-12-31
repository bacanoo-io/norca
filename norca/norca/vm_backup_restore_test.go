// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/backup/s3fake"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

// The job of a backup has the digest of its time. When the source has another image by
// now, and no version of the job is left that has the old one, the restored job gets the
// digest of today, and the result says so.
func TestVMJob_FromABackup(t *testing.T) {
	ci.Parallel(t)

	s3 := s3fake.New()
	defer s3.Close()
	identity, err := age.GenerateX25519Identity()
	must.NoError(t, err)
	s, root, cleanup := TestACLServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.DevMode = false
		c.DataDir = t.TempDir()
		c.Backup = testBackupConfig(s3, identity, false)
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForKeyring(t, s)
	waitOperatorKinds(t, s)
	c := &certTest{t: t, s: s, token: root.SecretID}
	c.writeVMStore("company", func(spec map[string]any) { spec["default"] = true })

	job := vmJob(nil)
	second := job.TaskGroups[0].Copy()
	second.Name, second.Services = "other", nil
	job.TaskGroups = append(job.TaskGroups, second)
	_, err = c.registerVMJob(job)
	must.NoError(t, err)
	var saved structs.BackupSaveResponse
	must.NoError(t, s.RPC("Backup.Save", &structs.BackupSaveRequest{WriteRequest: c.write("")}, &saved))

	restore := func(dryRun bool) *structs.BackupRestoreItemResult {
		t.Helper()
		var resp structs.BackupRestoreResponse
		must.NoError(t, s.RPC("Backup.Restore", &structs.BackupRestoreRequest{
			ID: saved.ID, AgeIdentity: identity.String(), DryRun: dryRun,
			Items:        []*structs.BackupRestoreItem{{Type: structs.BackupRestoreItemJob, Namespace: job.Namespace, ID: job.ID}},
			WriteRequest: c.write(""),
		}, &resp))
		must.Len(t, 1, resp.Results)
		return resp.Results[0]
	}
	purge := func() {
		t.Helper()
		must.NoError(t, c.callJob("Deregister", &structs.JobDeregisterRequest{JobID: job.ID, Purge: true,
			WriteRequest: c.write(job.Namespace)}, &structs.JobDeregisterResponse{}))
	}
	mustBeAbsent := func() {
		t.Helper()
		stored, err := s.State().JobByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		must.Nil(t, stored)
	}
	digests := func() []any {
		var out []any
		for _, tg := range c.storedJob(job).TaskGroups {
			out = append(out, tg.Tasks[0].Config["image_digest"])
		}
		return out
	}
	const note = `; group "vm", task "vm": the source has another image with the name "company/debian-13" now: ` +
		`config.image_digest is left out, and the servers fill in the digest of today` +
		`; group "other", task "vm": the source has another image`

	// The source has the image of the backup.
	purge()
	res := restore(false)
	must.Eq(t, "", res.Error)
	must.StrNotContains(t, res.Description, "image")
	must.Eq(t, []any{testVMImageDigest, testVMImageDigest}, digests())

	// A version of the job has the old image, so a node can have it too.
	c.writeVMStore("company", setVMImage(testVMImageDigest2))
	must.StrNotContains(t, restore(true).Description, "digest of today")
	res = restore(false)
	must.Eq(t, "", res.Error)
	must.StrContains(t, res.Description, "This version of the job keeps its own one")
	must.StrNotContains(t, res.Description, "digest of today")
	must.Eq(t, []any{testVMImageDigest, testVMImageDigest}, digests())

	// No version is left.
	purge()
	res = restore(true)
	must.Eq(t, "", res.Error)
	must.StrContains(t, res.Description, note)
	mustBeAbsent()
	res = restore(false)
	must.Eq(t, "", res.Error)
	must.StrContains(t, res.Description, note)
	must.Eq(t, []any{testVMImageDigest2, testVMImageDigest2}, digests())

	// All else that is wrong with the image is an error as before.
	for want, change := range map[string]func(spec map[string]any){
		`is blocked by the administrator (VMStore "company")`: func(spec map[string]any) {
			setVMImage(testVMImageDigest2)(spec)
			setBlocked(testVMImageDigest2)(spec)
		},
		`the source "company" has no image "debian-13"`: func(spec map[string]any) {
			images := spec["image"].(map[string]any)
			images["debian-14"] = images["debian-13"]
			delete(images, "debian-13")
		},
		`can use no source of images with the name "company"`: func(spec map[string]any) { spec["namespaces"] = []any{"prod"} },
	} {
		if stored, _ := s.State().JobByID(nil, job.Namespace, job.ID); stored != nil {
			purge()
		}
		c.writeVMStore("company", change)
		res = restore(false)
		must.StrContains(t, res.Error, want)
		// Only the blocked one is an image that is there with another digest.
		must.Eq(t, strings.Contains(want, "blocked"), strings.Contains(res.Description, "digest of today"))
		mustBeAbsent()
	}
}
