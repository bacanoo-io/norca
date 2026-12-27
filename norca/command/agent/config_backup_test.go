// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/backup"
	"github.com/bacanoo-io/norca/rigger/sign"
	"github.com/shoenig/test/must"
)

func TestConfig_Backup_Parse(t *testing.T) {
	ci.Parallel(t)

	id1, err := age.GenerateX25519Identity()
	must.NoError(t, err)
	id2, err := age.GenerateX25519Identity()
	must.NoError(t, err)
	backupDir := filepath.ToSlash(t.TempDir())

	hcl := `
server {
  enabled = true
  backup {
    enabled            = true
    interval           = "2h"
    jitter             = "10m"
    timeout            = "45m"
    retry_interval     = "5m"
    part_size          = "32MiB"
    upload_concurrency = 2
    include_keyring    = true
    verify_checksum    = true
    browse_cache_ttl   = "1m"
    require_approval   = true
    approval_ttl       = "30m"

    destination "primary" {
      type    = "s3"
      bucket  = "company-norca-backup-eu"
      prefix  = "norca/${region}"
      region  = "eu-central-1"
      sse     = "aws:kms"
      kms_key = "arn:aws:kms:eu-central-1:111111111111:key/abcd"
    }

    destination "local" {
      type   = "directory"
      path   = "` + backupDir + `"
      prefix = "norca/${region}"
    }

    destination "secondary" {
      type             = "s3"
      endpoint         = "https://s3.other-cloud.example.com"
      bucket           = "norca-backup-dr"
      force_path_style = true
      access_key       = "AKIA"
      secret_key       = "secret"
      prune            = false
      encryption {
        recipients = ["` + id2.Recipient().String() + `"]
      }
    }

    encryption {
      mode       = "age"
      recipients = ["` + id1.Recipient().String() + `"]
    }

    retention {
      keep_hourly  = 12
      keep_daily   = 7
      keep_weekly  = 0
      min_keep     = 5
    }
  }
}
`
	path := filepath.Join(t.TempDir(), "server.hcl")
	must.NoError(t, os.WriteFile(path, []byte(hcl), 0o600))

	c, err := ParseConfigFile(path)
	must.NoError(t, err)
	must.NotNil(t, c.Server.Backup)

	cfg, err := c.Server.Backup.toServerConfig()
	must.NoError(t, err)
	must.True(t, cfg.Enabled)
	must.Eq(t, 2*time.Hour, cfg.Interval)
	must.Eq(t, 10*time.Minute, cfg.Jitter)
	must.Eq(t, 45*time.Minute, cfg.Timeout)
	must.Eq(t, 5*time.Minute, cfg.RetryInterval)
	must.Eq(t, uint64(32<<20), cfg.PartSize)
	must.Eq(t, 2, cfg.UploadConcurrency)
	must.True(t, cfg.VerifyChecksum)
	must.Eq(t, time.Minute, cfg.BrowseCacheTTL)
	must.True(t, cfg.RequireApproval)
	must.Eq(t, 30*time.Minute, cfg.ApprovalTTL)
	must.Len(t, 3, cfg.Destinations)

	// Two-person approval of full restores can't be turned off.
	noApproval := c.Server.Backup.Copy()
	noApproval.RequireApproval = pointer.Of(false)
	_, err = noApproval.toServerConfig()
	must.ErrorContains(t, err, "require_approval")
	merged := c.Server.Backup.Merge(&BackupConfig{ApprovalTTL: "2h"})
	must.Eq(t, "2h", merged.ApprovalTTL)
	must.True(t, *merged.RequireApproval)

	primary := cfg.Destination("primary")
	must.Eq(t, "norca/${region}", primary.Prefix)
	must.Eq(t, "aws:kms", primary.SSE)
	must.True(t, primary.Prune)
	must.Nil(t, primary.Encryption)

	local := cfg.Destination("local")
	must.Eq(t, backup.DestinationTypeDirectory, local.Type)
	must.Eq(t, backupDir, local.Path)
	must.True(t, local.Prune)

	secondary := cfg.Destination("secondary")
	must.True(t, secondary.ForcePathStyle)
	must.False(t, secondary.Prune)
	must.Eq(t, []string{id2.Recipient().String()}, secondary.Encryption.Recipients)
	must.Eq(t, []string{id2.Recipient().String()}, cfg.EncryptionFor(secondary).Recipients)
	must.Eq(t, []string{id1.Recipient().String()}, cfg.EncryptionFor(primary).Recipients)

	must.Eq(t, &backup.RetentionConfig{
		KeepHourly: 12, KeepDaily: 7, KeepWeekly: 0, KeepMonthly: 12, MinKeep: 5, KeepFailed: 10,
	}, cfg.Retention)

	// Secrets are redacted for the agent self endpoint.
	redacted := c.Server.Backup.Copy()
	redacted.Redact()
	must.Eq(t, "<redacted>", redacted.Destinations[2].SecretKey)
	must.Eq(t, "secret", c.Server.Backup.Destinations[2].SecretKey)
}

func TestConfig_Backup_ParseErrors(t *testing.T) {
	ci.Parallel(t)

	for name, hcl := range map[string]string{
		"unknown key":             `server { backup { bogus = 1 } }`,
		"unknown destination key": `server { backup { destination "a" { type = "s3" bucket = "b" bogus = 1 } } }`,
	} {
		path := filepath.Join(t.TempDir(), "server.hcl")
		must.NoError(t, os.WriteFile(path, []byte(hcl), 0o600))
		_, err := ParseConfigFile(path)
		must.ErrorContains(t, err, "bogus", must.Sprint(name))
	}

	for name, b := range map[string]*BackupConfig{
		"no destination": {Enabled: pointer.Of(true)},
		"bad duration":   {Interval: "soon"},
		"both":           {Interval: "1h", Schedule: "0 * * * *"},
		"no recipients": {Destinations: []*BackupDestinationConfig{
			{Name: "a", Bucket: "b"},
		}},
		"kms": {
			Destinations: []*BackupDestinationConfig{{Name: "a", Bucket: "b"}},
			Encryption:   &BackupEncryptionConfig{Mode: "kms", KMSKey: "k"},
		},
		"azure": {
			Destinations: []*BackupDestinationConfig{{Name: "a", Type: "azure", Bucket: "b"}},
		},
	} {
		_, err := b.toServerConfig()
		must.Error(t, err, must.Sprint(name))
	}

	// A directory destination needs an absolute path and takes no S3 keys.
	recipients := &BackupEncryptionConfig{Recipients: []string{"age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"}}
	for name, tc := range map[string]struct {
		dest *BackupDestinationConfig
		err  string
	}{
		"relative path": {&BackupDestinationConfig{Name: "a", Type: "directory", Path: "backups"},
			`path "backups" must be absolute`},
		"no path": {&BackupDestinationConfig{Name: "a", Type: "directory"}, "missing path"},
		"bucket": {&BackupDestinationConfig{Name: "a", Type: "directory", Path: filepath.ToSlash(t.TempDir()), Bucket: "b"},
			`bucket is not supported by type "directory"`},
		"path on s3": {&BackupDestinationConfig{Name: "a", Bucket: "b", Path: "/x"},
			`path is only supported by type "directory"`},
	} {
		b := &BackupConfig{Destinations: []*BackupDestinationConfig{tc.dest}, Encryption: recipients}
		_, err := b.toServerConfig()
		must.ErrorContains(t, err, tc.err, must.Sprint(name))
	}
}

func TestConfig_Backup_Merge(t *testing.T) {
	ci.Parallel(t)

	a := &BackupConfig{
		Enabled:  pointer.Of(false),
		Interval: "1h",
		Destinations: []*BackupDestinationConfig{
			{Name: "primary", Bucket: "a"},
			{Name: "dr", Bucket: "dr"},
		},
		Encryption: &BackupEncryptionConfig{Recipients: []string{"age1a"}},
		Signing:    &BackupSigningConfig{KeyFile: "a", TrustedKeys: []string{"a"}},
		Retention:  &BackupRetentionConfig{KeepHourly: pointer.Of(24), MinKeep: pointer.Of(3)},
	}
	b := &BackupConfig{
		Enabled:      pointer.Of(true),
		Destinations: []*BackupDestinationConfig{{Name: "primary", Bucket: "b"}},
		Encryption:   &BackupEncryptionConfig{Recipients: []string{"age1b"}},
		Signing:      &BackupSigningConfig{TrustedKeys: []string{"b"}},
		Retention:    &BackupRetentionConfig{MinKeep: pointer.Of(5)},
	}
	m := a.Merge(b)
	must.True(t, *m.Enabled)
	must.Eq(t, "1h", m.Interval)
	must.Len(t, 2, m.Destinations)
	must.Eq(t, "b", m.Destinations[0].Bucket)
	must.Eq(t, "dr", m.Destinations[1].Bucket)
	must.Eq(t, []string{"age1b"}, m.Encryption.Recipients)
	must.Eq(t, &BackupSigningConfig{KeyFile: "a", TrustedKeys: []string{"b"}}, m.Signing)
	must.Eq(t, 24, *m.Retention.KeepHourly)
	must.Eq(t, 5, *m.Retention.MinKeep)

	// a is unchanged.
	must.False(t, *a.Enabled)
	must.Eq(t, "a", a.Destinations[0].Bucket)
	must.Eq(t, 3, *a.Retention.MinKeep)
}

// A later file moves the backups from interval to schedule or back: the one
// it sets replaces the other one, which can't be set back to empty and
// excludes it.
func TestConfig_Backup_Merge_IntervalSchedule(t *testing.T) {
	ci.Parallel(t)

	m := (&BackupConfig{Interval: "1h"}).Merge(&BackupConfig{Schedule: "0 3 * * *"})
	must.Eq(t, "", m.Interval)
	must.Eq(t, "0 3 * * *", m.Schedule)
	cfg, err := m.toServerConfig()
	must.NoError(t, err)
	must.Eq(t, "0 3 * * *", cfg.Schedule)

	m = (&BackupConfig{Schedule: "0 3 * * *"}).Merge(&BackupConfig{Interval: "2h"})
	must.Eq(t, "2h", m.Interval)
	must.Eq(t, "", m.Schedule)
	cfg, err = m.toServerConfig()
	must.NoError(t, err)
	must.Eq(t, 2*time.Hour, cfg.Interval)

	// a file that sets neither keeps what there is
	m = (&BackupConfig{Schedule: "0 3 * * *"}).Merge(&BackupConfig{Jitter: "1m"})
	must.Eq(t, "0 3 * * *", m.Schedule)

	// one file with both is still an error
	m = (&BackupConfig{Interval: "1h"}).Merge(&BackupConfig{Interval: "2h", Schedule: "0 3 * * *"})
	_, err = m.toServerConfig()
	must.ErrorContains(t, err, "mutually exclusive")
}

func TestConfig_Backup_Signing(t *testing.T) {
	ci.Parallel(t)
	key, err := sign.GenerateKey()
	must.NoError(t, err)
	private, err := sign.MarshalPrivateKey(key, nil)
	must.NoError(t, err)
	public, err := sign.MarshalPublicKey(&key.PublicKey)
	must.NoError(t, err)
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "backup.key")
	must.NoError(t, os.WriteFile(keyFile, private, 0o600))
	parse := func(signing string) (*backup.Config, error) {
		path := filepath.Join(dir, "server.hcl")
		must.NoError(t, os.WriteFile(path, []byte("server {\n  backup {\n    signing {\n"+signing+"\n    }\n  }\n}\n"), 0o600))
		c, err := ParseConfigFile(path)
		if err != nil {
			return nil, err
		}
		return c.Server.Backup.Copy().toServerConfig()
	}

	cfg, err := parse("key_file = \"" + filepath.ToSlash(keyFile) + "\"\ntrusted_keys = [<<EOF\n" + string(public) + "EOF\n]")
	must.NoError(t, err)
	must.Eq(t, filepath.ToSlash(keyFile), cfg.Signing.KeyFile)
	must.Len(t, 1, cfg.Signing.TrustedKeys)

	_, err = parse(`key_file = "` + filepath.ToSlash(dir) + `/none.key"`)
	must.ErrorContains(t, err, "signing: key_file")
	_, err = parse(`trusted_keys = ["none"]`)
	must.ErrorContains(t, err, "signing: trusted_keys[0]")
	_, err = parse(`trusted_key = "none"`)
	must.ErrorContains(t, err, "trusted_key")
}
