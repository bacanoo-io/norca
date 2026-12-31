// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/command/agent"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/backup"
	"github.com/bacanoo-io/norca/norca/norca/backup/s3fake"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/bacanoo-io/norca/rigger/sign"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

func TestOperatorBackupCommands_Implement(t *testing.T) {
	ci.Parallel(t)
	var _ cli.Command = &OperatorBackupCommand{}
	var _ cli.Command = &OperatorBackupListCommand{}
	var _ cli.Command = &OperatorBackupInspectCommand{}
	var _ cli.Command = &OperatorBackupContentsCommand{}
	var _ cli.Command = &OperatorBackupDiffCommand{}
	var _ cli.Command = &OperatorBackupSaveCommand{}
	var _ cli.Command = &OperatorBackupPinCommand{}
	var _ cli.Command = &OperatorBackupDeleteCommand{}
	var _ cli.Command = &OperatorBackupRestoreCommand{}
	var _ cli.Command = &OperatorBackupDownloadCommand{}
	var _ cli.Command = &OperatorBackupApproveCommand{}
	var _ cli.Command = &OperatorBackupRejectCommand{}
	var _ cli.Command = &OperatorBackupRestoresCommand{}
	var _ cli.Command = &OperatorBackupRestoreBootstrapCommand{}
}

// TestOperatorBackup_RestoreBootstrapHelpManualProcedure checks that the
// short manual procedure of the help keeps the step that makes removing the
// alloc directory safe: removing it through the alloc-dir mounts a stopped
// agent leaves in place would delete the host volumes mounted there.
func TestOperatorBackup_RestoreBootstrapHelpManualProcedure(t *testing.T) {
	ci.Parallel(t)
	help := strings.Join(strings.Fields((&OperatorBackupRestoreBootstrapCommand{}).Help()), " ")
	stop := strings.Index(help, "stop the agent")
	unmount := strings.Index(help, "restart the host (or stop the tasks and unmount the alloc-dir mounts)")
	remove := strings.Index(help, "remove the client state")
	must.Positive(t, stop)
	must.Greater(t, stop, unmount, must.Sprint("the host restart or unmount step after stopping the agent"))
	must.Greater(t, unmount, remove, must.Sprint("the client state and alloc dir removed after the unmount step"))
}

func TestOperatorBackup_ParseBackupURL(t *testing.T) {
	ci.Parallel(t)

	dcfg, id, err := parseBackupURL("s3://dr/norca/eu/2026/10/24/20261024T140000Z-1834567/")
	must.NoError(t, err)
	must.Eq(t, backup.DestinationTypeS3, dcfg.Type)
	must.Eq(t, "dr", dcfg.Bucket)
	must.Eq(t, "norca/eu", dcfg.Prefix)
	must.Eq(t, "20261024T140000Z-1834567", id)

	// A backup at the root of the bucket.
	dcfg, id, err = parseBackupURL("s3://dr/2026/10/24/20261024T140000Z-1834567")
	must.NoError(t, err)
	must.Eq(t, "/", dcfg.Prefix)
	must.Eq(t, "20261024T140000Z-1834567", id)

	// A destination prefix: the latest backup.
	dcfg, id, err = parseBackupURL("s3://dr/norca/eu/")
	must.NoError(t, err)
	must.Eq(t, "norca/eu", dcfg.Prefix)
	must.Eq(t, "", id)

	// A folder of a directory: the directory holds the dated folders.
	dcfg, id, err = parseBackupURL("file:///srv/copy/norca/eu/2026/10/24/20261024T140000Z-1834567/")
	must.NoError(t, err)
	must.Eq(t, backup.DestinationTypeDirectory, dcfg.Type)
	must.Eq(t, filepath.FromSlash("/srv/copy/norca/eu"), dcfg.Path)
	must.Eq(t, "/", dcfg.Prefix)
	must.Eq(t, "20261024T140000Z-1834567", id)
	dcfg, id, err = parseBackupURL("file:///srv/copy/norca/eu")
	must.NoError(t, err)
	must.Eq(t, filepath.FromSlash("/srv/copy/norca/eu"), dcfg.Path)
	must.Eq(t, "", id)
	dcfg, _, err = parseBackupURL("file:///C:/backups/norca/eu/")
	must.NoError(t, err)
	must.Eq(t, filepath.FromSlash("C:/backups/norca/eu"), dcfg.Path)
	dcfg, _, err = parseBackupURL("file://server/share/norca/eu/")
	must.NoError(t, err)
	must.Eq(t, filepath.FromSlash("//server/share/norca/eu"), dcfg.Path)

	_, _, err = parseBackupURL("s3://dr/norca/2026/10/25/20261024T140000Z-1834567/")
	must.ErrorContains(t, err, "must end with")
	_, _, err = parseBackupURL("file:///srv/2026/10/25/20261024T140000Z-1834567/")
	must.ErrorContains(t, err, "must end with")
	_, _, err = parseBackupURL("https://dr/norca/eu/")
	must.ErrorContains(t, err, "file:///")
	_, _, err = parseBackupURL("/srv/copy/norca/eu/")
	must.ErrorContains(t, err, "s3://")
}

// TestOperatorBackup_RestoreBootstrap builds a new single-server cluster
// from a backup of another one in the fake S3 store: the keyring first,
// then the state, so the Variables of the backup are readable.
func TestOperatorBackup_RestoreBootstrap(t *testing.T) {
	// Not parallel: the S3 credentials come from the environment.
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "testsecret")

	s3 := s3fake.New()
	defer s3.Close()
	identity, err := age.GenerateX25519Identity()
	must.NoError(t, err)
	tmpDir := t.TempDir()
	identityFile := filepath.Join(tmpDir, "key.txt")
	must.NoError(t, os.WriteFile(identityFile, []byte(identity.String()+"\n"), 0o600))

	serverConfig := func(dir string, withBackup bool) func(c *agent.Config) {
		return func(c *agent.Config) {
			c.DevMode = false
			c.DataDir = filepath.Join(tmpDir, dir)
			c.AdvertiseAddrs.HTTP = "127.0.0.1"
			c.AdvertiseAddrs.RPC = "127.0.0.1"
			c.AdvertiseAddrs.Serf = "127.0.0.1"
			if withBackup {
				c.Server.Backup = &agent.BackupConfig{
					Destinations: []*agent.BackupDestinationConfig{{
						Name: "primary", Type: "s3", Endpoint: s3.Endpoint(), Bucket: "backups", Region: "us-east-1",
						ForcePathStyle: pointer.Of(true), AccessKey: "test", SecretKey: "testsecret",
					}},
					Encryption: &agent.BackupEncryptionConfig{Recipients: []string{identity.Recipient().String()}},
				}
			}
		}
	}

	// The old cluster: a job and a Variables entry, backed up.
	oldSrv, oldClient, oldURL := testServer(t, false, serverConfig("old", true))
	defer oldSrv.Shutdown()
	testutil.WaitForLeader(t, oldSrv.Agent.RPC)
	job := testJob("bootstrapped")
	_, _, err = oldClient.Jobs().Register(job, nil)
	must.NoError(t, err)
	var saved *api.BackupSaveResponse
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			if _, _, err := oldClient.Variables().Create(&api.Variable{
				Path: "app/config", Items: api.VariableItems{"password": "s3cr3t"}}, nil); err != nil {
				return err
			}
			saved, _, err = oldClient.Backups().Save(nil, nil)
			return err
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(200*time.Millisecond),
	))
	from := "s3://backups/norca/global/" + saved.Backup.Path + "/"

	// The new cluster: a single, empty server.
	newSrv, newClient, newURL := testServer(t, false, serverConfig("new", false))
	defer newSrv.Shutdown()
	testutil.WaitForLeader(t, newSrv.Agent.RPC)

	run := func(url string, args ...string) (int, string, string) {
		ui := cli.NewMockUi()
		cmd := &OperatorBackupRestoreBootstrapCommand{Meta: Meta{Ui: ui}}
		code := cmd.Run(append([]string{"-address=" + url, "-endpoint", s3.Endpoint(), "-force-path-style",
			"-s3-region", "us-east-1"}, args...))
		return code, ui.OutputWriter.String(), ui.ErrorWriter.String()
	}

	// The old cluster is not new; a wrong identity can't read the backup.
	code, _, errOut := run(oldURL, "-age-identity", identityFile, "-from", from)
	must.One(t, code)
	must.StrContains(t, errOut, "not new")
	other, err := age.GenerateX25519Identity()
	must.NoError(t, err)
	otherFile := filepath.Join(tmpDir, "other.txt")
	must.NoError(t, os.WriteFile(otherFile, []byte(other.String()+"\n"), 0o600))
	code, _, errOut = run(newURL, "-age-identity", otherFile, "-from", from)
	must.One(t, code)
	must.StrContains(t, errOut, "does not match")

	// The latest backup of the destination prefix, into the new server.
	code, out, errOut := run(newURL, "-age-identity", identityFile, "-from", "s3://backups/norca/global/")
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, saved.ID)
	must.StrContains(t, out, "Restored 1 root keys (1 new)")
	must.StrContains(t, errOut, "The origin of the backup was not checked")
	must.StrContains(t, out, "Clients that survived the old servers resync by themselves (see 'norca node status').")

	restored, _, err := newClient.Jobs().Info(*job.ID, nil)
	must.NoError(t, err)
	must.Eq(t, *job.ID, *restored.ID)
	variable, _, err := newClient.Variables().Read("app/config", nil)
	must.NoError(t, err)
	must.Eq(t, "s3cr3t", variable.Items["password"])
}

// TestOperatorBackup_DirectoryRestoreBootstrap takes a backup into a
// directory destination, shows its location and the missing download URL,
// then builds a new cluster from a copy of its folder.
func TestOperatorBackup_DirectoryRestoreBootstrap(t *testing.T) {
	ci.Parallel(t)

	identity, err := age.GenerateX25519Identity()
	must.NoError(t, err)
	tmpDir := t.TempDir()
	identityFile := filepath.Join(tmpDir, "key.txt")
	must.NoError(t, os.WriteFile(identityFile, []byte(identity.String()+"\n"), 0o600))
	backupDir := filepath.Join(tmpDir, "backups")

	// The old servers sign their backups.
	newKey := func(name string) (private, public string) {
		key, err := sign.GenerateKey()
		must.NoError(t, err)
		text, err := sign.MarshalPrivateKey(key, nil)
		must.NoError(t, err)
		private, public = filepath.Join(tmpDir, name+".key"), filepath.Join(tmpDir, name+".pub")
		must.NoError(t, os.WriteFile(private, text, 0o600))
		text, err = sign.MarshalPublicKey(&key.PublicKey)
		must.NoError(t, err)
		must.NoError(t, os.WriteFile(public, text, 0o600))
		return private, public
	}
	signingKey, trustedKeys := newKey("backup")
	_, otherKeys := newKey("other")

	serverConfig := func(dir string, withBackup bool) func(c *agent.Config) {
		return func(c *agent.Config) {
			c.DevMode = false
			c.DataDir = filepath.Join(tmpDir, dir)
			c.AdvertiseAddrs.HTTP = "127.0.0.1"
			c.AdvertiseAddrs.RPC = "127.0.0.1"
			c.AdvertiseAddrs.Serf = "127.0.0.1"
			if withBackup {
				c.Server.Backup = &agent.BackupConfig{
					Destinations: []*agent.BackupDestinationConfig{{
						Name: "local", Type: "directory", Path: backupDir,
					}},
					Encryption: &agent.BackupEncryptionConfig{Recipients: []string{identity.Recipient().String()}},
					Signing:    &agent.BackupSigningConfig{KeyFile: signingKey},
				}
			}
		}
	}

	oldSrv, oldClient, oldURL := testServer(t, false, serverConfig("old", true))
	defer oldSrv.Shutdown()
	testutil.WaitForLeader(t, oldSrv.Agent.RPC)
	job := testJob("from-folder")
	_, _, err = oldClient.Jobs().Register(job, nil)
	must.NoError(t, err)
	var saved *api.BackupSaveResponse
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			saved, _, err = oldClient.Backups().Save(nil, nil)
			return err
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(200*time.Millisecond),
	))
	folder := filepath.Join(backupDir, "norca", "global", filepath.FromSlash(saved.Backup.Path))
	_, err = os.Stat(filepath.Join(folder, "state.snap.age"))
	must.NoError(t, err)

	// inspect shows the location as a file:// URL.
	ui := cli.NewMockUi()
	code := (&OperatorBackupInspectCommand{Meta: Meta{Ui: ui}}).Run([]string{"-address=" + oldURL, saved.ID})
	must.Zero(t, code, must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), "file://")
	must.StrContains(t, ui.OutputWriter.String(), filepath.ToSlash(saved.Backup.Path))

	// There is no download URL; the error names the file.
	ui = cli.NewMockUi()
	code = (&OperatorBackupDownloadCommand{Meta: Meta{Ui: ui}}).Run([]string{"-address=" + oldURL, saved.ID})
	must.One(t, code)
	must.StrContains(t, ui.ErrorWriter.String(), "not available for directory destinations")
	must.StrContains(t, ui.ErrorWriter.String(), "state.snap.age")

	// Copy the backup folder off the server, as an administrator would.
	copyDir := filepath.Join(tmpDir, "copy")
	copied := filepath.Join(copyDir, "eu-1", filepath.FromSlash(saved.Backup.Path))
	must.NoError(t, os.MkdirAll(copied, 0o700))
	entries, err := os.ReadDir(folder)
	must.NoError(t, err)
	for _, e := range entries {
		buf, err := os.ReadFile(filepath.Join(folder, e.Name()))
		must.NoError(t, err)
		must.NoError(t, os.WriteFile(filepath.Join(copied, e.Name()), buf, 0o600))
	}

	newSrv, newClient, newURL := testServer(t, false, serverConfig("new", false))
	defer newSrv.Shutdown()
	testutil.WaitForLeader(t, newSrv.Agent.RPC)

	from := "file://" + filepath.ToSlash(copied) + "/"
	if !strings.HasPrefix(filepath.ToSlash(copied), "/") {
		from = "file:///" + filepath.ToSlash(copied) + "/"
	}
	ui = cli.NewMockUi()
	cmd := &OperatorBackupRestoreBootstrapCommand{Meta: Meta{Ui: ui}}
	code = cmd.Run([]string{"-address=" + newURL, "-age-identity", identityFile, "-from", from, "-trusted-keys", otherKeys})
	must.One(t, code)
	must.StrContains(t, ui.ErrorWriter.String(), "no trusted key signed it")

	ui = cli.NewMockUi()
	cmd = &OperatorBackupRestoreBootstrapCommand{Meta: Meta{Ui: ui}}
	code = cmd.Run([]string{"-address=" + newURL, "-age-identity", identityFile, "-from", from, "-trusted-keys", trustedKeys})
	must.Zero(t, code, must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), saved.ID)
	must.StrContains(t, ui.OutputWriter.String(), "Signed by the trusted key "+saved.Backup.SignedBy)
	must.StrNotContains(t, ui.ErrorWriter.String(), "was not checked")

	restored, _, err := newClient.Jobs().Info(*job.ID, nil)
	must.NoError(t, err)
	must.Eq(t, *job.ID, *restored.ID)

	// The S3 options don't apply to a folder.
	ui = cli.NewMockUi()
	cmd = &OperatorBackupRestoreBootstrapCommand{Meta: Meta{Ui: ui}}
	code = cmd.Run([]string{"-address=" + newURL, "-age-identity", identityFile, "-from", from,
		"-endpoint", "https://s3.example.com", "-force"})
	must.One(t, code)
	must.StrContains(t, ui.ErrorWriter.String(), `endpoint is not supported by type "directory"`)
}

// TestOperatorBackup_RestoreBootstrapConsulKV: the values of the Consul KV are
// sealed with the root key of the empty server, so the restored state has to
// name that key too: the servers that join get no others. Without the keyring of
// the backup its values cannot be opened, and the command says so.
func TestOperatorBackup_RestoreBootstrapConsulKV(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name    string
		keyring bool
	}{{"with the keyring", true}, {"without the keyring", false}} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			identity, err := age.GenerateX25519Identity()
			must.NoError(t, err)
			tmpDir := t.TempDir()
			identityFile := filepath.Join(tmpDir, "key.txt")
			must.NoError(t, os.WriteFile(identityFile, []byte(identity.String()+"\n"), 0o600))
			backupDir := filepath.Join(tmpDir, "backups")

			start := func(dir string, configure func(c *agent.Config)) (*agent.TestAgent, *api.Client, string) {
				srv, client, url := testServer(t, false, func(c *agent.Config) {
					c.DevMode = false
					c.NodeName = dir
					c.DataDir = filepath.Join(tmpDir, dir)
					c.AdvertiseAddrs.HTTP = "127.0.0.1"
					c.AdvertiseAddrs.RPC = "127.0.0.1"
					c.AdvertiseAddrs.Serf = "127.0.0.1"
					c.Server.Bus = &agent.BusConfig{Enabled: pointer.Of(true), MaxMemory: "32MiB", MaxStorage: "128MiB"}
					configure(c)
				})
				testutil.WaitForLeader(t, srv.Agent.RPC)
				return srv, client, url
			}
			within := func(fn func() error) {
				t.Helper()
				must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(fn), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))
			}

			oldSrv, oldClient, _ := start("old", func(c *agent.Config) {
				c.Server.Backup = &agent.BackupConfig{
					Destinations: []*agent.BackupDestinationConfig{{
						Name: "local", Type: "directory", Path: backupDir,
					}},
					Encryption:     &agent.BackupEncryptionConfig{Recipients: []string{identity.Recipient().String()}},
					IncludeKeyring: &tc.keyring,
				}
			})
			within(func() error {
				return oldSrv.Agent.RPC(structs.ConsulKVPutRPCMethod, &structs.ConsulKVPutRequest{
					Key: "app/db", Value: []byte("s3cr3t"),
					WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default"},
				}, &structs.ConsulKVWriteResponse{})
			})
			saved, _, err := oldClient.Backups().Save(nil, nil)
			must.NoError(t, err)
			must.NotNil(t, saved)

			newSrv, newClient, newURL := start("new", func(*agent.Config) {})
			readKV := func() (string, error) {
				var resp structs.ConsulKVGetResponse
				err := newSrv.Agent.RPC(structs.ConsulKVGetRPCMethod, &structs.ConsulKVGetRequest{
					Key: "app/db", QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default"}}, &resp)
				if err != nil || len(resp.Entries) == 0 {
					return "", err
				}
				return string(resp.Entries[0].Value), nil
			}
			// The bucket and the first root key of the empty server.
			var emptyKey string
			within(func() error {
				keys, _, err := newClient.Keyring().List(nil)
				if err != nil {
					return err
				}
				if len(keys) != 1 {
					return fmt.Errorf("the new server has %d root keys", len(keys))
				}
				emptyKey = keys[0].KeyID
				_, err = readKV()
				return err
			})

			from := filepath.ToSlash(filepath.Join(backupDir, "norca", "global"))
			ui := cli.NewMockUi()
			code := (&OperatorBackupRestoreBootstrapCommand{Meta: Meta{Ui: ui}}).Run([]string{"-address=" + newURL,
				"-age-identity", identityFile, "-from", "file:///" + strings.TrimPrefix(from, "/") + "/"})
			must.Zero(t, code, must.Sprint(ui.ErrorWriter.String()))
			if !tc.keyring {
				must.StrContains(t, ui.ErrorWriter.String(),
					"The backup has no keyring: its Variables and the encrypted values of its Consul KV can't be decrypted")
				must.StrContains(t, ui.ErrorWriter.String(), "The Consul KV was not restored")
				return
			}
			must.StrContains(t, ui.OutputWriter.String(), "Restored 1 keys of the Consul KV")

			value, err := readKV()
			must.NoError(t, err)
			must.Eq(t, "s3cr3t", value)
			within(func() error {
				keys, _, err := newClient.Keyring().List(nil)
				if err != nil {
					return err
				}
				states := map[bool]api.RootKeyState{}
				for _, key := range keys {
					states[key.KeyID == emptyKey] = key.State
				}
				if len(keys) != 2 || states[true] != api.RootKeyStateInactive || states[false] != api.RootKeyStateActive {
					return fmt.Errorf("%d root keys, that of the empty server is %q, that of the backup %q",
						len(keys), states[true], states[false])
				}
				return nil
			})
		})
	}
}

func TestOperatorBackup_FullRestoreFlags(t *testing.T) {
	ci.Parallel(t)

	ui := cli.NewMockUi()
	cmd := &OperatorBackupRestoreCommand{Meta: Meta{Ui: ui}}
	must.One(t, cmd.Run([]string{"-full", "-age-identity", "key.txt", "20261024T140000Z-1"}))
	must.StrContains(t, ui.ErrorWriter.String(), "-confirm <region>")

	ui = cli.NewMockUi()
	cmd = &OperatorBackupRestoreCommand{Meta: Meta{Ui: ui}}
	must.One(t, cmd.Run([]string{"-full", "-job", "web", "-confirm", "global", "20261024T140000Z-1"}))
	must.StrContains(t, ui.ErrorWriter.String(), "takes no")

	// Every item flag counts: a full restore takes none of them, and one of
	// them alone is something to restore (the run then gets as far as
	// reading the age identity).
	for _, item := range [][]string{
		{"-quota", "q1"},
		{"-admission-policy", "p1"},
		{"-network-policy", "np1"},
		{"-admin-network-policy", "anp1"},
		{"-intention", "web"},
		{"-external-service", "db"},
		{"-custom-object", "example.com/Widget/w1"},
		{"-consul-kv", "app/key"},
	} {
		ui = cli.NewMockUi()
		cmd = &OperatorBackupRestoreCommand{Meta: Meta{Ui: ui}}
		must.One(t, cmd.Run(append([]string{"-full", "-confirm", "global"}, append(item, "20261024T140000Z-1")...)))
		must.StrContains(t, ui.ErrorWriter.String(), "takes no", must.Sprint(item))
		must.StrContains(t, ui.ErrorWriter.String(), item[0], must.Sprint(item))

		ui = cli.NewMockUi()
		cmd = &OperatorBackupRestoreCommand{Meta: Meta{Ui: ui}}
		must.One(t, cmd.Run(append(item, "20261024T140000Z-1")))
		must.StrNotContains(t, ui.ErrorWriter.String(), "Nothing to restore", must.Sprint(item))
		must.StrContains(t, ui.ErrorWriter.String(), "an age identity is required", must.Sprint(item))
	}

	// Without an item the message names every item flag.
	ui = cli.NewMockUi()
	cmd = &OperatorBackupRestoreCommand{Meta: Meta{Ui: ui}}
	must.One(t, cmd.Run([]string{"-age-identity", "key.txt", "20261024T140000Z-1"}))
	must.StrContains(t, ui.ErrorWriter.String(), "Nothing to restore")
	must.StrContains(t, ui.ErrorWriter.String(), "-custom-object")

	ui = cli.NewMockUi()
	approve := &OperatorBackupApproveCommand{Meta: Meta{Ui: ui}}
	must.One(t, approve.Run([]string{"abc"}))
	must.StrContains(t, ui.ErrorWriter.String(), "-age-identity")
}

func TestOperatorBackup_Helpers(t *testing.T) {
	ci.Parallel(t)

	labels, err := parseBackupLabels([]string{"note=before upgrade", "ticket=OPS-1"})
	must.NoError(t, err)
	must.Eq(t, map[string]string{"note": "before upgrade", "ticket": "OPS-1"}, labels)
	_, err = parseBackupLabels([]string{"novalue"})
	must.Error(t, err)

	name, n, err := splitAt("web@3")
	must.NoError(t, err)
	must.Eq(t, "web", name)
	must.Eq(t, uint64(3), *n)
	name, n, err = splitAt("nomad/jobs/web")
	must.NoError(t, err)
	must.Eq(t, "nomad/jobs/web", name)
	must.Nil(t, n)
	_, _, err = splitAt("web@x")
	must.Error(t, err)

	_, err = readAgeIdentity("")
	must.ErrorContains(t, err, "-age-identity")
}

func TestOperatorBackup_EndToEnd(t *testing.T) {
	ci.Parallel(t)

	s3 := s3fake.New()
	defer s3.Close()
	identity, err := age.GenerateX25519Identity()
	must.NoError(t, err)
	tmpDir := t.TempDir()
	identityFile := filepath.Join(tmpDir, "key.txt")
	must.NoError(t, os.WriteFile(identityFile, []byte("# test key\n"+identity.String()+"\n"), 0o600))

	srv, _, url := testServer(t, false, func(c *agent.Config) {
		c.DevMode = false
		c.DataDir = filepath.Join(tmpDir, "server")
		c.AdvertiseAddrs.HTTP = "127.0.0.1"
		c.AdvertiseAddrs.RPC = "127.0.0.1"
		c.AdvertiseAddrs.Serf = "127.0.0.1"
		c.Server.Backup = &agent.BackupConfig{
			Destinations: []*agent.BackupDestinationConfig{{
				Name: "primary", Type: "s3", Endpoint: s3.Endpoint(), Bucket: "backups", Region: "us-east-1",
				ForcePathStyle: pointer.Of(true), AccessKey: "test", SecretKey: "testsecret",
			}},
			Encryption: &agent.BackupEncryptionConfig{Recipients: []string{identity.Recipient().String()}},
		}
	})
	defer srv.Shutdown()
	testutil.WaitForLeader(t, srv.Agent.RPC)

	run := func(cmd cli.Command, args ...string) (int, string, string) {
		ui := cli.NewMockUi()
		switch c := cmd.(type) {
		case *OperatorBackupSaveCommand:
			c.Meta = Meta{Ui: ui}
		case *OperatorBackupListCommand:
			c.Meta = Meta{Ui: ui}
		case *OperatorBackupContentsCommand:
			c.Meta = Meta{Ui: ui}
		case *OperatorBackupRestoreCommand:
			c.Meta = Meta{Ui: ui}
		case *OperatorBackupPinCommand:
			c.Meta = Meta{Ui: ui}
		}
		code := cmd.Run(append([]string{"-address=" + url}, args...))
		return code, ui.OutputWriter.String(), ui.ErrorWriter.String()
	}

	// Save (retried until the keyring is initialized).
	var out string
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			code, o, _ := run(&OperatorBackupSaveCommand{}, "-label", "note=cli")
			out = o
			return code == 0
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(200*time.Millisecond),
	))
	id := regexp.MustCompile(`Backup "([^"]+)" complete`).FindStringSubmatch(out)
	must.Len(t, 2, id, must.Sprint(out))

	code, out, errOut := run(&OperatorBackupListCommand{})
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, id[1])
	must.StrContains(t, out, "note=cli")

	code, out, errOut = run(&OperatorBackupContentsCommand{}, "-age-identity", identityFile, "-type", "namespaces", id[1])
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, "default")

	code, _, errOut = run(&OperatorBackupContentsCommand{}, id[1])
	must.One(t, code)
	must.StrContains(t, errOut, "-age-identity")

	code, out, errOut = run(&OperatorBackupRestoreCommand{}, "-age-identity", identityFile, "-dry-run",
		"-restore-namespace", "default", id[1])
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, "would update")

	code, out, errOut = run(&OperatorBackupPinCommand{}, id[1])
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, "pinned=true")
}

// TestOperatorBackup_RestoreSecret restores a secret from a backup as a new
// version with the CLI.
func TestOperatorBackup_RestoreSecret(t *testing.T) {
	ci.Parallel(t)
	const value = "canary-cli-7d1e-value"

	s3 := s3fake.New()
	defer s3.Close()
	identity, err := age.GenerateX25519Identity()
	must.NoError(t, err)
	tmpDir := t.TempDir()
	identityFile := filepath.Join(tmpDir, "key.txt")
	must.NoError(t, os.WriteFile(identityFile, []byte(identity.String()+"\n"), 0o600))

	srv, client, url := testServer(t, false, func(c *agent.Config) {
		c.DevMode = false
		c.DataDir = filepath.Join(tmpDir, "server")
		c.AdvertiseAddrs.HTTP = "127.0.0.1"
		c.AdvertiseAddrs.RPC = "127.0.0.1"
		c.AdvertiseAddrs.Serf = "127.0.0.1"
		c.Server.Backup = &agent.BackupConfig{
			Destinations: []*agent.BackupDestinationConfig{{
				Name: "primary", Type: "s3", Endpoint: s3.Endpoint(), Bucket: "backups", Region: "us-east-1",
				ForcePathStyle: pointer.Of(true), AccessKey: "test", SecretKey: "testsecret",
			}},
			Encryption: &agent.BackupEncryptionConfig{Recipients: []string{identity.Recipient().String()}},
		}
	})
	defer srv.Shutdown()
	testutil.WaitForLeader(t, srv.Agent.RPC)

	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			_, _, err := client.Secrets().Write("app/db", &api.SecretWrite{Items: map[string]string{"k": value}}, nil)
			return err
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(200*time.Millisecond),
	))
	var saved *api.BackupSaveResponse
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			saved, _, err = client.Backups().Save(nil, nil)
			return err
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(200*time.Millisecond),
	))
	_, _, err = client.Secrets().Write("app/db", &api.SecretWrite{Items: map[string]string{"k": "two"}}, nil)
	must.NoError(t, err)

	run := func(args ...string) (int, string, string) {
		ui := cli.NewMockUi()
		cmd := &OperatorBackupRestoreCommand{Meta: Meta{Ui: ui}}
		code := cmd.Run(append([]string{"-address=" + url, "-age-identity", identityFile}, args...))
		return code, ui.OutputWriter.String(), ui.ErrorWriter.String()
	}

	code, out, errOut := run("-secret", "app/db", saved.ID)
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, "restored as version 3")
	must.StrNotContains(t, out, value)
	read, _, err := client.Secrets().Read("app/db", 0, nil)
	must.NoError(t, err)
	must.Eq(t, 3, read.Version)
	must.Eq(t, value, read.Items["k"])

	code, out, errOut = run("-dry-run", "-secret", "app/db", "-version", "1", "-with-metadata", saved.ID)
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, "secret default/app/db version 1")
	must.StrContains(t, out, "would update as version 4")

	code, out, errOut = run("-json", "-secret", "app/db@0", saved.ID)
	must.One(t, code)
	must.StrContains(t, out, "check index mismatch")

	code, out, _ = run("-secret", "app/db", "-version", "9", saved.ID)
	must.One(t, code)
	must.StrContains(t, out, "not in the backup")

	code, out, errOut = run("-json", "-secret", "app/db", saved.ID)
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, `"NewVersion": 4`)
	must.StrContains(t, out, `"BackupVersion": 1`)
	must.StrNotContains(t, out, value)

	// Flag validation.
	code, _, errOut = run("-secret", "a", "-secret", "b", "-version", "1", saved.ID)
	must.One(t, code)
	must.StrContains(t, errOut, "single -secret")
	code, _, errOut = run("-job", "web", "-with-metadata", saved.ID)
	must.One(t, code)
	must.StrContains(t, errOut, "only used with -secret")
}
