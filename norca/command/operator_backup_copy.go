// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/helper/raftutil"
	"github.com/bacanoo-io/norca/norca/norca/backup"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// backupCopy is what restore-bootstrap says about a backup that it copied, also with -json.
type backupCopy struct {
	ID           string
	Region       string
	StartedAt    time.Time
	NorcaVersion string
	RaftIndex    uint64

	// Size is the sum of the encrypted objects in bytes.
	Size int64

	// SignedBy is the ID of the trusted key that signed the backup; empty when nobody asked.
	SignedBy string

	// HasKeyring is false when the servers of the backup do not store their keyring in it. Then
	// they did not look for missing keys either, and MissingKeys is empty.
	HasKeyring  bool
	MissingKeys []*api.BackupMissingKey

	// EphemeralDiskJobs are the task groups that keep data in their ephemeral disk. That data
	// is in no backup.
	EphemeralDiskJobs []*ephemeralDiskJob
}

type ephemeralDiskJob struct {
	Namespace string
	JobID     string
	TaskGroup string
	Sticky    bool
	Migrate   bool
}

// checkCopyFlags returns an error if the flags that were given do not go together. region is the
// one of the flag: the variable of the environment names the region of a living cluster.
func checkCopyFlags(given map[string]bool, copyTo, region string) error {
	switch {
	case !given["copy-to"] && given["json"]:
		return errors.New("-json is only used with -copy-to")
	case !given["copy-to"]:
		return nil
	case copyTo == "":
		// As from a variable that is not set. Without this check the cluster would be restored.
		return errors.New("-copy-to needs a directory: use -copy-to <dir>")
	case given["force"]:
		return errors.New("-force can't be used with -copy-to, which restores nothing")
	case given["allow-region-change"]:
		return errors.New("-allow-region-change can't be used with -copy-to: use -region with the region of the backup")
	case region == "":
		return errors.New("-copy-to needs -region <region>, the region that the backup must be of: no server is asked for it")
	}
	return nil
}

// interruptSignals are the signals that end the command, without those that it was started to
// outlive, as with nohup or in the background of a script.
func interruptSignals() []os.Signal {
	signals := []os.Signal{syscall.SIGTERM}
	for _, s := range []os.Signal{os.Interrupt, syscall.SIGHUP} {
		if !signal.Ignored(s) {
			signals = append(signals, s)
		}
	}
	return signals
}

// copyBackup copies and checks a backup without a cluster, and prints what it is.
func (c *OperatorBackupRestoreBootstrapCommand) copyBackup(from backup.Destination, opts *backup.CopyOptions, json bool) int {
	ctx, stop := signal.NotifyContext(context.Background(), interruptSignals()...)
	defer stop()

	var jobs []*ephemeralDiskJob
	opts.ReadState = func(archive io.Reader) (err error) {
		jobs, err = ephemeralDiskJobs(archive)
		return err
	}
	result, err := backup.CopyToDirectory(ctx, from, opts)
	if err != nil {
		if ctx.Err() != nil {
			c.Ui.Error(fmt.Sprintf("Interrupted, the backup is not copied: %s", err))
		} else {
			c.Ui.Error(fmt.Sprintf("Error copying the backup: %s", err))
		}
		return 1
	}
	record := result.Record
	objects := record.Destinations[0].Objects
	hasKeyring := objects[structs.BackupObjectKeyring] != nil
	if record.SignedBy == "" {
		c.Ui.Warn(originNotChecked)
	}
	if result.SignatureErr != nil {
		c.Ui.Warn(fmt.Sprintf("The signature of the backup could not be read, so the copy has none and -trusted-keys refuses it: %s",
			result.SignatureErr))
	}
	if !hasKeyring {
		c.Ui.Warn("The backup has no keyring: after a restore its Variables and the encrypted values of its Consul KV can't be decrypted, " +
			"and its secret store opens only with its old seal")
	}

	copied := &backupCopy{
		ID:                record.ID,
		Region:            record.Region,
		StartedAt:         record.StartedAt,
		NorcaVersion:      record.NorcaVersion,
		RaftIndex:         record.RaftIndex,
		SignedBy:          record.SignedBy,
		HasKeyring:        hasKeyring,
		MissingKeys:       []*api.BackupMissingKey{},
		EphemeralDiskJobs: jobs,
	}
	for _, obj := range objects {
		copied.Size += obj.Size
	}
	for _, k := range record.MissingKeys {
		copied.MissingKeys = append(copied.MissingKeys, &api.BackupMissingKey{KeyID: k.KeyID, NeededFor: k.NeededFor})
	}
	if json {
		out, err := Format(true, "", copied)
		if err != nil {
			c.Ui.Error(fmt.Sprintf("Error formatting output: %s", err))
			return 1
		}
		c.Ui.Output(out)
		return 0
	}
	c.Ui.Output(formatBackupCopy(copied, fileFrom(opts.Dir, record.Path)))
	return 0
}

// ephemeralDiskJobs returns the task groups in the archive of a state that keep data in their
// ephemeral disk, by namespace and job as the state has them. A dead job has no such data any more.
func ephemeralDiskJobs(archive io.Reader) ([]*ephemeralDiskJob, error) {
	jobs := []*ephemeralDiskJob{}
	err := raftutil.JobsFromArchive(archive, func(job *structs.Job) {
		if job.Status == structs.JobStatusDead {
			return
		}
		for _, tg := range job.TaskGroups {
			if d := tg.EphemeralDisk; d != nil && (d.Sticky || d.Migrate) {
				jobs = append(jobs, &ephemeralDiskJob{Namespace: job.Namespace, JobID: job.ID, TaskGroup: tg.Name,
					Sticky: d.Sticky, Migrate: d.Migrate})
			}
		}
	})
	return jobs, err
}

// formatBackupCopy ends with a line that has the ID alone, for scripts.
func formatBackupCopy(b *backupCopy, from string) string {
	missing := printable(formatMissingKeys(b.MissingKeys))
	if !b.HasKeyring {
		missing = "all, the backup has no keyring"
	}
	out := formatKV([]string{
		fmt.Sprintf("ID|%s", b.ID),
		fmt.Sprintf("Region|%s", b.Region),
		fmt.Sprintf("Started|%s", formatTime(b.StartedAt)),
		fmt.Sprintf("Norca Version|%s", b.NorcaVersion),
		fmt.Sprintf("Raft Index|%d", b.RaftIndex),
		fmt.Sprintf("Size|%d bytes", b.Size),
		fmt.Sprintf("Signed By|%s", b.SignedBy),
		fmt.Sprintf("Missing Keys|%s", missing),
		fmt.Sprintf("Restore With|-from %s", from),
	})
	if len(b.EphemeralDiskJobs) > 0 {
		rows := []string{"Namespace|Job|Task Group|Sticky|Migrate"}
		for _, j := range b.EphemeralDiskJobs {
			rows = append(rows, fmt.Sprintf("%s|%s|%s|%t|%t", printable(j.Namespace), printable(j.JobID),
				printable(j.TaskGroup), j.Sticky, j.Migrate))
		}
		out += "\n\nThese jobs keep data in their ephemeral disk. This data is not in the backup:\n" + formatList(rows)
	}
	return out + "\n\nThe backup is copied and checked:\n" + b.ID
}

// printable returns a name from a backup as it is, or quoted when it has characters that change
// the terminal: nobody may have checked where the backup comes from.
func printable(s string) string {
	if q := strconv.Quote(s); q != `"`+s+`"` {
		return q
	}
	return s
}

// fileFrom returns the URL for -from of a backup in a directory.
func fileFrom(dir, backupPath string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	u := &url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(dir, filepath.FromSlash(backupPath))) + "/"}
	if share, ok := strings.CutPrefix(u.Path, "//"); ok {
		var rest string
		u.Host, rest, _ = strings.Cut(share, "/") // a network share of Windows
		u.Path = "/" + rest
	} else if !strings.HasPrefix(u.Path, "/") {
		u.Path = "/" + u.Path // a drive of Windows
	}
	return u.String()
}
