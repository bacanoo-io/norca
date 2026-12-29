// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/admission"
	"github.com/bacanoo-io/norca/norca/norca/backup"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/posener/complete"
)

type OperatorBackupRestoreBootstrapCommand struct {
	Meta
}

const originNotChecked = "The origin of the backup was not checked, as no -trusted-keys are given: " +
	"everybody who can write to the store can have written it"

func (c *OperatorBackupRestoreBootstrapCommand) Name() string {
	return "operator backup restore-bootstrap"
}

func (c *OperatorBackupRestoreBootstrapCommand) Synopsis() string {
	return "Build a new cluster from a backup"
}

func (c *OperatorBackupRestoreBootstrapCommand) Help() string {
	helpText := `
Usage: norca operator backup restore-bootstrap [options] -from <url>

  Build a new cluster from a backup, for disaster recovery or a migration to
  another cloud. The backup is read from the S3-compatible store or from a
  directory, and decrypted on the machine running this command, with the age
  identity of the administrators; neither the identity nor the S3 credentials
  are sent to the cluster.

  Start a single new server first, with the region of the backup in its
  configuration and bootstrap_expect = 1, and bootstrap its ACLs if they are
  enabled. Then run this command against it with that management token. The
  command writes the keys of the backup into the server's keystore, then
  restores the Raft state of the backup, and re-wraps the key of its secret
  store with the seal of the new server (backups taken before Norca wrote
  that key: enter the old shares with 'norca operator unseal -recover').
  Afterwards the ACL tokens of the
  backup are in effect, and the other new servers can join; they replicate
  the state and the keys from the first one.

  -from is the folder of a backup, for example
  s3://norca-backup-dr/norca/eu-aws/2026/10/24/20261024T140000Z-1834567/, or
  the prefix of a destination (s3://norca-backup-dr/norca/eu-aws/) to restore
  the latest backup. The S3 credentials are read from the environment
  (AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or MINIO_ACCESS_KEY and
  MINIO_SECRET_KEY), the shared credentials file or the instance profile.

  A backup in a directory of this machine, for example one copied from a
  directory destination, is a file:// URL of the same form: the backup folder
  (file:///srv/copy/norca/eu-1/2026/10/24/20261024T140000Z-1834567/) or the
  folder holding latest.json (file:///srv/copy/norca/eu-1/). On Windows, use
  file:///C:/backups/norca/eu-1/. The S3 options don't apply to it.

  With -copy-to the command restores nothing and contacts no server. It reads
  the whole backup and checks its checksums, its signature, its region, its
  Norca version and the identity, then leaves a copy in a directory, encrypted
  as the backup is. Run it before you start the first new server. The restore
  then takes the copy, with the -from that the command prints:

      $ norca operator backup restore-bootstrap -region <region> \
          -age-identity key.txt -trusted-keys backup.pub \
          -from s3://norca-backup-dr/norca/eu-aws/ -copy-to ./backup

  The region of the backup must match the region of the server; the region
  references of the jobs are not rewritten. The cluster must be new: one
  server and no jobs, unless -force is given.

  Clients that survived the loss of the old servers resync by themselves
  once they reach the new servers and trust their CA: a client whose state
  comes from the old cluster history is told to resync, drops its local
  state and follows the new cluster. Point such a client at the new servers
  (and, if they use another CA, give it the new CA); there is nothing else to
  do. A client with 'auto_resync = false' in its client block does not do
  it: follow the manual procedure of the documentation for it. Save the
  dynamic node metadata, stop the agent, restart the host (or stop the
  tasks and unmount the alloc-dir mounts), remove the client state and the
  alloc directory but keep 'client-id' and 'secret-id', start the agent
  again and apply the metadata. Removing the alloc directory through the
  mounts a stopped agent leaves in place deletes the data of the host
  volumes mounted there. 'norca node status' shows the progress:
  while a client resyncs by itself its node is initializing; the node
  carries the open resync mark until the client has resynced (with
  'auto_resync = false' the status stays unchanged and the mark waits for the
  manual procedure).

General Options:

  ` + generalOptionsUsage(usageOptsDefault) + `

Restore Bootstrap Options:
` + backupIdentityUsage + `

  -from <url>
    The s3:// or file:// URL of the backup folder, or of a destination prefix
    for the latest backup.

  -endpoint <url>
    The S3-compatible endpoint, for example https://s3.example.com. Empty
    means AWS S3.

  -s3-region <region>
    The region of the bucket.

  -force-path-style
    Use path-style bucket addressing, as most S3-compatible stores need.

  -credentials-file <path>
    An AWS shared credentials file, with -profile.

  -profile <name>
    The profile of the shared credentials file.

  -ca-file <path>
    A PEM bundle of CAs to trust for the endpoint.

  -trusted-keys <path>
    A file with the public keys (PEM) of which one must have signed the
    backup: the trusted_keys of the backup signing block of the old servers.
    Without it the origin of the backup is not checked, and everybody who can
    write to the store can have written it.

  -copy-to <dir>
    Copy the backup into this directory and check it there, without a
    cluster. The directory must be empty, or new in a directory that exists.
    -region is required: it is the region that the backup must be of. After
    an error or an interrupt the directory is as it was before. The options
    for the connection to a server have no effect. The last line of the
    output is the ID of the backup alone. Before it stand the region, the
    time, the Norca version, the Raft index, the size, the signer and the
    missing keys of the backup, and the jobs with 'sticky' or 'migrate' in
    their 'ephemeral_disk', whose data is not in the backup. A warning says
    when the backup has no keyring.

  -json
    With -copy-to, print these facts in JSON format.

  -allow-region-change
    Restore a backup of another region. The region references of the jobs
    are not rewritten.

  -force
    Restore into a cluster that is not new: every change of its state is
    lost.
`
	return strings.TrimSpace(helpText)
}

func (c *OperatorBackupRestoreBootstrapCommand) AutocompleteFlags() complete.Flags {
	return mergeAutocompleteFlags(c.Meta.AutocompleteFlags(FlagSetClient),
		complete.Flags{
			"-age-identity":        complete.PredictFiles("*"),
			"-from":                complete.PredictAnything,
			"-endpoint":            complete.PredictAnything,
			"-s3-region":           complete.PredictAnything,
			"-force-path-style":    complete.PredictNothing,
			"-credentials-file":    complete.PredictFiles("*"),
			"-profile":             complete.PredictAnything,
			"-ca-file":             complete.PredictFiles("*"),
			"-trusted-keys":        complete.PredictFiles("*"),
			"-copy-to":             complete.PredictDirs("*"),
			"-json":                complete.PredictNothing,
			"-allow-region-change": complete.PredictNothing,
			"-force":               complete.PredictNothing,
		})
}

func (c *OperatorBackupRestoreBootstrapCommand) AutocompleteArgs() complete.Predictor {
	return complete.PredictNothing
}

// parseBackupURL splits an s3:// or file:// URL into the destination it
// names and the backup ID; the ID is empty for a destination prefix. An s3://
// URL is a bucket and a prefix; a file:// URL is a directory with an empty
// prefix.
func parseBackupURL(raw string) (*backup.DestinationConfig, string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, "", fmt.Errorf("invalid -from URL: %w", err)
	}
	var dcfg *backup.DestinationConfig
	var p string
	switch {
	case u.Scheme == "s3" && u.Host != "":
		dcfg = &backup.DestinationConfig{Name: "from", Type: backup.DestinationTypeS3, Bucket: u.Host}
		p = strings.Trim(u.Path, "/")
	case u.Scheme == "file" && u.Path != "":
		dcfg = &backup.DestinationConfig{Name: "from", Type: backup.DestinationTypeDirectory}
		p = strings.TrimSuffix(u.Path, "/")
		switch {
		case u.Host != "" && u.Host != "localhost":
			// A UNC path: file://host/share/...
			p = "//" + u.Host + p
		case len(p) >= 3 && p[0] == '/' && p[2] == ':':
			// A Windows drive: file:///C:/...
			p = p[1:]
		}
	default:
		return nil, "", fmt.Errorf("-from must be an s3://<bucket>/<path> or a file:///<path> URL")
	}

	prefix, id := p, ""
	last := path.Base(p)
	if _, _, perr := backup.ParseID(last); p != "" && perr == nil {
		folder, _ := backup.PathFor(last)
		if p != folder && !strings.HasSuffix(p, "/"+folder) {
			return nil, "", fmt.Errorf("backup folder %q must end with %s", p, folder)
		}
		prefix, id = strings.TrimSuffix(strings.TrimSuffix(p, folder), "/"), last
	}

	if dcfg.Type == backup.DestinationTypeDirectory {
		if prefix == "" {
			prefix = "/"
		}
		dcfg.Path = filepath.FromSlash(prefix)
		prefix = ""
	}
	// An empty prefix would select the default one; "/" is the root of the
	// bucket or the directory.
	dcfg.Prefix = prefix
	if dcfg.Prefix == "" {
		dcfg.Prefix = "/"
	}
	return dcfg, id, nil
}

func (c *OperatorBackupRestoreBootstrapCommand) Run(args []string) int {
	var identityPath, from, trustedPath, copyTo string
	var allowRegionChange, force, json bool
	// The S3 options; a file:// URL rejects them.
	s3 := &backup.DestinationConfig{}

	flags := c.Meta.FlagSet(c.Name(), FlagSetClient)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	flags.StringVar(&identityPath, "age-identity", "", "")
	flags.StringVar(&from, "from", "", "")
	flags.StringVar(&s3.Endpoint, "endpoint", "", "")
	flags.StringVar(&s3.Region, "s3-region", "", "")
	flags.BoolVar(&s3.ForcePathStyle, "force-path-style", false, "")
	flags.StringVar(&s3.CredentialsFile, "credentials-file", "", "")
	flags.StringVar(&s3.Profile, "profile", "", "")
	flags.StringVar(&s3.CAFile, "ca-file", "", "")
	flags.StringVar(&trustedPath, "trusted-keys", "", "")
	flags.StringVar(&copyTo, "copy-to", "", "")
	flags.BoolVar(&json, "json", false, "")
	flags.BoolVar(&allowRegionChange, "allow-region-change", false, "")
	flags.BoolVar(&force, "force", false, "")
	if err := flags.Parse(args); err != nil {
		return 1
	}
	if len(flags.Args()) != 0 {
		c.Ui.Error("This command takes no arguments")
		c.Ui.Error(commandErrorText(c))
		return 1
	}
	if from == "" {
		c.Ui.Error("The backup to restore is required: use -from s3://<bucket>/<path> or -from file:///<path>")
		return 1
	}
	given := make(map[string]bool)
	flags.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if err := checkCopyFlags(given, copyTo, c.Meta.region); err != nil {
		c.Ui.Error(err.Error())
		return 1
	}

	dcfg, id, err := parseBackupURL(from)
	if err != nil {
		c.Ui.Error(err.Error())
		return 1
	}
	identity, err := readAgeIdentity(identityPath)
	if err != nil {
		c.Ui.Error(err.Error())
		return 1
	}
	ids, err := backup.ParseIdentities(identity)
	if err != nil {
		c.Ui.Error(err.Error())
		return 1
	}

	var trusted []*admission.TrustedKey
	if trustedPath != "" {
		text, err := os.ReadFile(trustedPath)
		if err == nil {
			trusted, err = backup.ParseTrustedKeys(string(text))
		}
		if err != nil {
			c.Ui.Error(fmt.Sprintf("Error reading -trusted-keys: %s", err))
			return 1
		}
	}

	dcfg.Endpoint, dcfg.Region, dcfg.ForcePathStyle = s3.Endpoint, s3.Region, s3.ForcePathStyle
	dcfg.CredentialsFile, dcfg.Profile, dcfg.CAFile = s3.CredentialsFile, s3.Profile, s3.CAFile
	if err := dcfg.Validate(); err != nil {
		c.Ui.Error(fmt.Sprintf("Invalid -from or S3 options: %s", err))
		return 1
	}
	dest, err := backup.NewDestination(dcfg, backup.DefaultConfig(), "")
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error opening %s: %s", from, err))
		return 1
	}

	if copyTo != "" {
		return c.copyBackup(dest, &backup.CopyOptions{ID: id, Dir: copyTo, Region: c.Meta.region, Trusted: trusted, Identities: ids}, json)
	}

	client, err := c.Meta.Client()
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error initializing client: %s", err))
		return 1
	}
	region := c.Meta.region
	if region == "" {
		if region, err = client.Agent().Region(); err != nil {
			c.Ui.Error(fmt.Sprintf("Error reading the region of the server: %s", err))
			return 1
		}
	}

	ctx := context.Background()
	if id == "" {
		if id, err = backup.ReadLatest(ctx, dest); err != nil {
			c.Ui.Error(fmt.Sprintf("Error reading the latest backup of %s: %s", from, err))
			return 1
		}
	}
	record, err := backup.ReadRecord(ctx, dest, id, trusted)
	if err != nil {
		if errors.Is(err, backup.ErrNotFound) {
			err = fmt.Errorf("backup %s not found", id)
		}
		c.Ui.Error(fmt.Sprintf("Error reading the manifest: %s", err))
		return 1
	}
	c.Ui.Output(fmt.Sprintf("Backup %s of region %q, taken %s by Norca %s at Raft index %d",
		record.ID, record.Region, formatTime(record.StartedAt), record.NorcaVersion, record.RaftIndex))
	if record.SignedBy != "" {
		c.Ui.Output(fmt.Sprintf("Signed by the trusted key %s", record.SignedBy))
	} else {
		c.Ui.Warn(originNotChecked)
	}
	for _, k := range record.MissingKeys {
		c.Ui.Warn(fmt.Sprintf("The backup lacks the key %s, needed for %s", k.KeyID, k.NeededFor))
	}
	if err := backup.CheckRestorable(record, region, allowRegionChange); err != nil {
		if record.Region != region && !allowRegionChange {
			c.Ui.Error(fmt.Sprintf("%s; use -allow-region-change to restore it anyway", err))
		} else {
			c.Ui.Error(err.Error())
		}
		return 1
	}

	if !force {
		if err := checkNewCluster(client); err != nil {
			c.Ui.Error(fmt.Sprintf("%s; use -force to restore into it anyway", err))
			return 1
		}
	}

	// Download and verify everything before the cluster is touched.
	archive, err := os.CreateTemp("", "norca-restore-*.snap")
	if err != nil {
		c.Ui.Error(err.Error())
		return 1
	}
	remove := func() {
		archive.Close()
		// Windows refuses it while another program, as a virus scanner, reads the file.
		for range 20 {
			if err := os.Remove(archive.Name()); err == nil || errors.Is(err, fs.ErrNotExist) {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	// The file has the state decrypted, and an interrupt ends the process without the deferred
	// calls. So it is handled until the file is gone.
	defer onInterrupt(remove)()
	defer remove()
	st := record.Destinations[0]
	size, err := backup.DownloadState(ctx, dest, record, st, ids, archive)
	if err != nil {
		c.Ui.Error(err.Error())
		return 1
	}
	keys, err := backup.ReadKeys(ctx, dest, record, st, ids)
	if err != nil {
		c.Ui.Error(err.Error())
		return 1
	}
	coreKey, err := backup.ReadSecretStoreKey(ctx, dest, record, st, ids)
	if err != nil {
		c.Ui.Error(err.Error())
		return 1
	}
	defer clear(coreKey)
	consulKV, err := backup.ReadConsulKV(ctx, dest, record, st, ids)
	if err != nil {
		c.Ui.Error(err.Error())
		return 1
	}
	c.Ui.Output(fmt.Sprintf("Downloaded and verified backup %s (Raft index %d, %d bytes)", record.ID, record.RaftIndex, size))

	// 1. The keystore.
	if len(keys) > 0 {
		resp, _, err := client.Keyring().Restore(apiRootKeys(keys), nil)
		if err != nil {
			c.Ui.Error(fmt.Sprintf("Error restoring the keyring: %s", err))
			return 1
		}
		c.Ui.Output(fmt.Sprintf("Restored %d root keys (%d new) on %s", len(keys), len(resp.Added),
			strings.Join(resp.Servers, ",")))
		for name, e := range resp.Errors {
			c.Ui.Warn(fmt.Sprintf("Root keys not restored on %s: %s", name, e))
		}
	} else {
		c.Ui.Warn("The backup has no keyring: its Variables can't be decrypted")
	}

	// 2. The Consul KV bucket of the system bus (Norca). It is not in the
	// Raft state, and the token of this command ends with that restore. A
	// failure does not stop the restore of the state.
	if consulKV != nil {
		entries := make([]*api.ConsulKVRestoreEntry, 0, len(consulKV.Entries))
		for _, e := range consulKV.Entries {
			entries = append(entries, &api.ConsulKVRestoreEntry{
				Namespace: e.Namespace, Path: e.Path, Key: e.Key, Value: e.Value,
				BusKey: consulkv.BusKey(e.Namespace, e.Path, e.Key)})
		}
		if restored, _, err := client.Operator().ConsulKVRestore(entries, nil); err != nil {
			c.Ui.Warn(fmt.Sprintf("The Consul KV was not restored: %s", err))
		} else {
			c.Ui.Output(fmt.Sprintf("Restored %d keys of the Consul KV", restored))
		}
	}

	// 3. The Raft state.
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		c.Ui.Error(err.Error())
		return 1
	}
	if _, err := client.Operator().SnapshotRestore(archive, nil); err != nil {
		c.Ui.Error(fmt.Sprintf("Error restoring the state: %s", err))
		return 1
	}
	c.Ui.Output(fmt.Sprintf("Restored the state of backup %s into region %q.", record.ID, region))

	// 4. The key of the secret store, wrapped again with the seal of this
	// region (Norca).
	c.recoverSecretStore(client, coreKey)
	c.Ui.Output("The ACL tokens of the backup are in effect now. Join the other new servers to this one.")
	c.Ui.Output("Clients that survived the old servers resync by themselves (see 'norca node status').")
	return 0
}

// onInterrupt has f called when the command is interrupted, before the process ends. The returned
// function ends that.
func onInterrupt(f func()) (stop func()) {
	interrupted, done := make(chan os.Signal, 1), make(chan struct{})
	signal.Notify(interrupted, interruptSignals()...)
	go func() {
		select {
		case <-interrupted:
			f()
			os.Exit(1)
		case <-done:
		}
	}()
	return func() {
		signal.Stop(interrupted)
		close(done)
	}
}

// interruptSignals are the signals that end the command. The one of a terminal that is closed is
// not among them when the command was started to outlive it, as with nohup.
func interruptSignals() []os.Signal {
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}
	return signals
}

// recoverSecretStore re-wraps the key of the restored secret store with
// the seals of the region, from the secret store key object of the backup.
// Without one (backups taken before Norca wrote it), a store wrapped by
// another seal is recovered with its old shares.
func (c *OperatorBackupRestoreBootstrapCommand) recoverSecretStore(client *api.Client, coreKey []byte) {
	if len(coreKey) > 0 {
		resp, _, err := client.Operator().SealRecover(&api.SealRecoverRequest{CoreKey: coreKey}, nil)
		switch {
		case err != nil && strings.Contains(err.Error(), "not initialized"):
		case err != nil:
			c.Ui.Warn(fmt.Sprintf("The secret store of the backup could not be re-wrapped: %s", err))
		case resp.Recovered:
			c.Ui.Output(fmt.Sprintf("The secret store key is wrapped by %s", strings.Join(resp.Seals, ", ")))
		}
		return
	}
	status, _, err := client.Operator().SealStatus("", nil)
	if err != nil {
		return
	}
	for _, s := range status.Servers {
		if s.SecretCoreRecovery {
			c.Ui.Warn("The secret store of the backup is wrapped by a seal this region does not use, and the backup " +
				"has no copy of its key: enter its old unseal shares with 'norca operator unseal -recover'.")
			return
		}
	}
}

// checkNewCluster returns an error unless the cluster has a single server
// and no jobs.
func checkNewCluster(client *api.Client) error {
	raft, err := client.Operator().RaftGetConfiguration(nil)
	if err != nil {
		return fmt.Errorf("failed to read the Raft configuration: %w", err)
	}
	if len(raft.Servers) > 1 {
		return fmt.Errorf("the cluster has %d servers, not a single new one", len(raft.Servers))
	}
	jobs, _, err := client.Jobs().List(&api.QueryOptions{Namespace: "*"})
	if err != nil {
		return fmt.Errorf("failed to list the jobs: %w", err)
	}
	if len(jobs) > 0 {
		return fmt.Errorf("the cluster is not new: it has %d jobs", len(jobs))
	}
	return nil
}

// apiRootKeys converts root keys for the HTTP API.
func apiRootKeys(keys []*structs.RootKey) []*api.RootKey {
	out := make([]*api.RootKey, 0, len(keys))
	for _, k := range keys {
		out = append(out, &api.RootKey{
			Meta: &api.RootKeyMeta{
				KeyID:       k.Meta.KeyID,
				Algorithm:   api.EncryptionAlgorithm(k.Meta.Algorithm),
				CreateTime:  k.Meta.CreateTime,
				CreateIndex: k.Meta.CreateIndex,
				ModifyIndex: k.Meta.ModifyIndex,
				State:       api.RootKeyState(k.Meta.State),
			},
			Key: k.Key,
		})
	}
	return out
}
