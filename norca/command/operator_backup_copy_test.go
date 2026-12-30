// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/command/agent"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/backup/s3fake"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/bacanoo-io/norca/rigger/sign"
)

// canary is in a variable of the state of the backup.
const canary = "canary-copy-4b7a-value"

// storedBackup is the signed backup of a cluster that is gone, in an S3 store and in a directory.
type storedBackup struct {
	tmpDir       string
	s3           *s3fake.Server
	saved        *api.Backup
	dir          string // of the directory destination, with its prefix
	identity     string
	identityFile string
	trustedKeys  string
	otherKeys    string
}

func newStoredBackup(t *testing.T) *storedBackup {
	t.Helper()
	// The S3 credentials come from the environment, so no test with this is parallel.
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "testsecret")

	b := &storedBackup{tmpDir: t.TempDir(), s3: s3fake.New()}
	t.Cleanup(b.s3.Close)
	identity, err := age.GenerateX25519Identity()
	must.NoError(t, err)
	b.identity = identity.String()
	write := func(name, content string) string {
		file := filepath.Join(b.tmpDir, name)
		must.NoError(t, os.WriteFile(file, []byte(content), 0o600))
		return file
	}
	b.identityFile = write("key.txt", b.identity+"\n")
	newKey := func(name string) (private, public string) {
		key, err := sign.GenerateKey()
		must.NoError(t, err)
		secret, err := sign.MarshalPrivateKey(key, nil)
		must.NoError(t, err)
		text, err := sign.MarshalPublicKey(&key.PublicKey)
		must.NoError(t, err)
		return write(name+".key", string(secret)), write(name+".pub", string(text))
	}
	signingKey, trusted := newKey("backup")
	b.trustedKeys = trusted
	_, b.otherKeys = newKey("other")
	b.dir = filepath.Join(b.tmpDir, "backups", "norca", "global")

	srv, client, _ := testServer(t, false, func(c *agent.Config) {
		bootstrapServer(b.tmpDir, "old")(c)
		c.Server.Backup = &agent.BackupConfig{
			Destinations: []*agent.BackupDestinationConfig{{
				Name: "primary", Type: "s3", Endpoint: b.s3.Endpoint(), Bucket: "backups", Region: "us-east-1",
				ForcePathStyle: pointer.Of(true), AccessKey: "test", SecretKey: "testsecret",
			}, {
				Name: "local", Type: "directory", Path: filepath.Join(b.tmpDir, "backups"),
			}},
			Encryption: &agent.BackupEncryptionConfig{Recipients: []string{identity.Recipient().String()}},
			Signing:    &agent.BackupSigningConfig{KeyFile: signingKey},
		}
	})
	defer srv.Shutdown()
	testutil.WaitForLeader(t, srv.Agent.RPC)

	_, err = client.Namespaces().Register(&api.Namespace{Name: "prod"}, nil)
	must.NoError(t, err)
	register := func(namespace, id string, disks ...*api.EphemeralDisk) {
		job := testJob(id)
		job.Namespace = &namespace
		group := *job.TaskGroups[0]
		job.TaskGroups = nil
		for i, disk := range disks {
			g := group
			g.Name = pointer.Of("group" + string(rune('1'+i)))
			g.EphemeralDisk = disk
			job.TaskGroups = append(job.TaskGroups, &g)
		}
		_, _, err := client.Jobs().Register(job, &api.WriteOptions{Namespace: namespace})
		must.NoError(t, err)
	}
	sticky := &api.EphemeralDisk{Sticky: pointer.Of(true)}
	register("default", "plain", &api.EphemeralDisk{SizeMB: pointer.Of(20)})
	register("default", "stopped", sticky)
	_, _, err = client.Jobs().Deregister("stopped", false, nil)
	must.NoError(t, err)
	register("prod", "db", &api.EphemeralDisk{Sticky: pointer.Of(true), Migrate: pointer.Of(true)}, nil,
		&api.EphemeralDisk{Migrate: pointer.Of(true)})
	register("default", "db", sticky)
	// A job that was stopped is dead only after the servers have worked on it.
	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			job, _, err := client.Jobs().Info("stopped", nil)
			if err == nil && *job.Status != structs.JobStatusDead {
				err = fmt.Errorf("the stopped job is %s", *job.Status)
			}
			return err
		}),
		wait.Timeout(2*time.Minute),
		wait.Gap(20*time.Millisecond),
	))

	must.Wait(t, wait.InitialSuccess(
		wait.ErrorFunc(func() error {
			if _, _, err := client.Variables().Create(&api.Variable{
				Path: "app/config", Items: api.VariableItems{"password": canary}}, nil); err != nil {
				return err
			}
			saved, _, err := client.Backups().Save(nil, nil)
			if err == nil {
				b.saved = saved.Backup
			}
			return err
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(200*time.Millisecond),
	))
	return b
}

// bootstrapServer is the configuration of a server that keeps its state in a directory.
func bootstrapServer(tmpDir, name string) func(c *agent.Config) {
	return func(c *agent.Config) {
		c.DevMode = false
		c.DataDir = filepath.Join(tmpDir, name)
		c.AdvertiseAddrs.HTTP = "127.0.0.1"
		c.AdvertiseAddrs.RPC = "127.0.0.1"
		c.AdvertiseAddrs.Serf = "127.0.0.1"
	}
}

// changeManifest writes the manifest in the directory again, without a new signature.
func (b *storedBackup) changeManifest(t *testing.T, change func(map[string]any)) {
	t.Helper()
	file := filepath.Join(b.dir, filepath.FromSlash(b.saved.Path), "manifest.json")
	var manifest map[string]any
	content, err := os.ReadFile(file)
	must.NoError(t, err)
	must.NoError(t, json.Unmarshal(content, &manifest))
	change(manifest)
	content, err = json.Marshal(manifest)
	must.NoError(t, err)
	must.NoError(t, os.WriteFile(file, content, 0o600))
}

func (b *storedBackup) s3Args(from string) []string {
	return []string{"-from", from, "-endpoint", b.s3.Endpoint(), "-force-path-style", "-s3-region", "us-east-1"}
}

// run runs the command as it is on the command line. Nothing that it says has a secret.
func (b *storedBackup) run(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	ui := cli.NewMockUi()
	code := (&OperatorBackupRestoreBootstrapCommand{Meta: Meta{Ui: ui}}).Run(args)
	out, errOut := ui.OutputWriter.String(), ui.ErrorWriter.String()
	for _, secret := range []string{b.identity, canary, "testsecret"} {
		must.StrNotContains(t, out+errOut, secret)
	}
	return code, out, errOut
}

func fileURLOf(dir string) string {
	return "file:///" + strings.TrimPrefix(filepath.ToSlash(dir), "/") + "/"
}

func lastLine(out string) string {
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	return lines[len(lines)-1]
}

// The copy is checked and described without a server: the address of the environment is that of
// one that must not get a request, or that is not there.
func TestOperatorBackupCopy(t *testing.T) {
	b := newStoredBackup(t)
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	closed := httptest.NewServer(nil)
	closed.Close()

	type disk struct {
		Namespace, JobID, TaskGroup string
		Sticky, Migrate             bool
	}
	disks := []disk{
		{"default", "db", "group1", true, false},
		{"prod", "db", "group1", true, true},
		{"prod", "db", "group3", false, true},
	}
	size := int64(0)
	for _, o := range b.saved.Destinations[0].Objects {
		size += o.Size
	}

	for _, tc := range []struct {
		name string
		addr string
		from []string
	}{
		{"S3, latest", closed.URL, b.s3Args("s3://backups/norca/global/")},
		{"S3, by ID", server.URL, b.s3Args("s3://backups/norca/global/" + b.saved.Path + "/")},
		{"directory, latest", server.URL, []string{"-from", fileURLOf(b.dir)}},
		{"directory, by ID", closed.URL, []string{"-from", fileURLOf(filepath.Join(b.dir, filepath.FromSlash(b.saved.Path)))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NORCA_ADDR", tc.addr)
			t.Setenv("NORCA_TOKEN", "token-of-a-living-cluster")
			dir := filepath.Join(t.TempDir(), "copy")
			args := append([]string{"-region", "global", "-age-identity", b.identityFile, "-trusted-keys", b.trustedKeys}, tc.from...)

			code, out, errOut := b.run(t, append(args, "-copy-to", dir)...)
			must.Zero(t, code, must.Sprint(errOut))
			must.Eq(t, "", errOut)
			must.Eq(t, b.saved.ID, lastLine(out))
			for _, field := range []string{
				`^ID +` + b.saved.ID, `Region +global`, `Started +` + regexp.QuoteMeta(formatTime(b.saved.StartedAt)),
				`Norca Version +` + regexp.QuoteMeta(b.saved.NorcaVersion), `Signed By +` + b.saved.SignedBy,
				fmt.Sprintf("Raft Index +%d$", b.saved.RaftIndex), fmt.Sprintf("Size +%d bytes$", size), `Missing Keys +<none>`,
				`^default +db +group1 +true +false$`, `^prod +db +group1 +true +true$`, `^prod +db +group3 +false +true$`,
			} {
				must.RegexMatch(t, regexp.MustCompile("(?m)"+strings.ReplaceAll(field, " +", ` +(= )?`)), out)
			}
			must.StrNotContains(t, out, "plain")
			must.StrNotContains(t, out, "stopped")

			jsonDir := filepath.Join(t.TempDir(), "copy")
			code, out, errOut = b.run(t, append(args, "-copy-to", jsonDir, "-json")...)
			must.Zero(t, code, must.Sprint(errOut))
			var got struct {
				ID, Region, NorcaVersion, SignedBy string
				StartedAt                          time.Time
				RaftIndex                          uint64
				Size                               int64
				MissingKeys                        []*api.BackupMissingKey
				EphemeralDiskJobs                  []disk
			}
			must.NoError(t, json.Unmarshal([]byte(out), &got))
			must.Eq(t, b.saved.ID, got.ID)
			must.Eq(t, "global", got.Region)
			must.Eq(t, b.saved.NorcaVersion, got.NorcaVersion)
			must.Eq(t, b.saved.SignedBy, got.SignedBy)
			must.True(t, b.saved.StartedAt.Equal(got.StartedAt))
			must.Eq(t, b.saved.RaftIndex, got.RaftIndex)
			must.Eq(t, size, got.Size)
			must.Eq(t, disks, got.EphemeralDiskJobs)
			must.StrContains(t, out, `"MissingKeys": []`)
		})
	}
	must.Zero(t, requests.Load())
}

func TestOperatorBackupCopy_Refused(t *testing.T) {
	b := newStoredBackup(t)
	other, err := age.GenerateX25519Identity()
	must.NoError(t, err)
	otherFile := filepath.Join(b.tmpDir, "other.txt")
	must.NoError(t, os.WriteFile(otherFile, []byte(other.String()+"\n"), 0o600))
	from := []string{"-from", fileURLOf(b.dir), "-age-identity", b.identityFile}
	closed := httptest.NewServer(nil)
	closed.Close()
	t.Setenv("NORCA_ADDR", closed.URL)
	t.Setenv("NORCA_REGION", "global") // of a living cluster, not of this backup

	for name, tc := range map[string]struct {
		args []string // DIR is the directory
		err  string
	}{
		"no region":           {[]string{"-copy-to", "DIR"}, "-copy-to needs -region <region>"},
		"no directory":        {[]string{"-copy-to", "", "-region", "global"}, "-copy-to needs a directory"},
		"another region":      {[]string{"-copy-to", "DIR", "-region", "us"}, `is of region "global", not "us"`},
		"force":               {[]string{"-copy-to", "DIR", "-region", "global", "-force"}, "-force can't be used with -copy-to"},
		"region change":       {[]string{"-copy-to", "DIR", "-region", "us", "-allow-region-change"}, "-allow-region-change can't be used with -copy-to"},
		"another key":         {[]string{"-copy-to", "DIR", "-region", "global", "-trusted-keys", b.otherKeys}, "no trusted key signed it"},
		"another identity":    {[]string{"-copy-to", "DIR", "-region", "global", "-age-identity", otherFile}, "does not match"},
		"-json alone":         {[]string{"-json"}, "-json is only used with -copy-to"},
		"a directory in use":  {[]string{"-copy-to", b.tmpDir, "-region", "global"}, "must be new or empty"},
		"an argument is left": {[]string{"-copy-to", "DIR", "-region", "global", "x"}, "takes no arguments"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "copy")
			args := append([]string{}, from...)
			for _, arg := range tc.args {
				args = append(args, strings.Replace(arg, "DIR", dir, 1))
			}
			code, out, errOut := b.run(t, args...)
			must.One(t, code)
			must.StrContains(t, errOut, tc.err)
			must.Eq(t, "", out)
			_, err := os.Stat(dir)
			must.ErrorIs(t, err, fs.ErrNotExist)
		})
	}
}

// Without trusted keys the command says that nobody checked the origin, on the error output, so
// that the output stays one of JSON.
func TestOperatorBackupCopy_OriginNotChecked(t *testing.T) {
	b := newStoredBackup(t)
	code, out, errOut := b.run(t, "-from", fileURLOf(b.dir), "-age-identity", b.identityFile, "-region", "global",
		"-copy-to", filepath.Join(t.TempDir(), "copy"), "-json")
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, errOut, "The origin of the backup was not checked")
	var got struct{ SignedBy string }
	must.NoError(t, json.Unmarshal([]byte(out), &got))
	must.Eq(t, "", got.SignedBy)
}

// A store that does not give the signature is no error as long as nobody asks for it.
func TestOperatorBackupCopy_SignatureNotReadable(t *testing.T) {
	b := newStoredBackup(t)
	file := filepath.Join(b.dir, filepath.FromSlash(b.saved.Path), "manifest.sig")
	must.NoError(t, os.Remove(file))
	must.NoError(t, os.Mkdir(file, 0o700))
	args := []string{"-from", fileURLOf(b.dir), "-age-identity", b.identityFile, "-region", "global", "-copy-to"}
	code, out, errOut := b.run(t, append(args, filepath.Join(t.TempDir(), "copy"))...)
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, errOut, "The signature of the backup could not be read, so the copy has none and -trusted-keys refuses it: ")
	must.StrContains(t, errOut, "manifest.sig: not a regular file")
	must.Eq(t, b.saved.ID, lastLine(out))

	code, _, errOut = b.run(t, append(args, filepath.Join(t.TempDir(), "copy"), "-trusted-keys", b.trustedKeys)...)
	must.One(t, code)
	must.StrContains(t, errOut, "failed to read the signature")
}

// A backup that lacks keys is copied, and says which. The names come from a manifest that nobody
// signed, so they can't reach the terminal as they are.
func TestOperatorBackupCopy_MissingKeys(t *testing.T) {
	b := newStoredBackup(t)
	b.changeManifest(t, func(manifest map[string]any) {
		manifest["missing_keys"] = []map[string]string{{"key_id": "k1", "needed_for": "variables\x1b[2J"}}
	})

	args := []string{"-from", fileURLOf(b.dir), "-age-identity", b.identityFile, "-region", "global", "-copy-to"}
	code, out, errOut := b.run(t, append(args, filepath.Join(t.TempDir(), "copy"))...)
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, out, `"k1 (variables\x1b[2J)"`)

	code, out, errOut = b.run(t, append(args, filepath.Join(t.TempDir(), "copy"), "-json")...)
	must.Zero(t, code, must.Sprint(errOut))
	var got struct {
		HasKeyring  bool
		MissingKeys []*api.BackupMissingKey
	}
	must.NoError(t, json.Unmarshal([]byte(out), &got))
	must.Eq(t, []*api.BackupMissingKey{{KeyID: "k1", NeededFor: "variables\x1b[2J"}}, got.MissingKeys)
	must.True(t, got.HasKeyring)
}

// A cluster with include_keyring = false does not look for missing keys, as it stores none. That
// is not the same as a backup that lacks nothing.
func TestOperatorBackupCopy_NoKeyring(t *testing.T) {
	b := newStoredBackup(t)
	b.changeManifest(t, func(manifest map[string]any) {
		objects := manifest["objects"].(map[string]any)
		must.MapContainsKey(t, objects, "keyring")
		delete(objects, "keyring")
	})
	const warning = "The backup has no keyring: after a restore its Variables and the encrypted values of its Consul KV can't be decrypted"

	args := []string{"-from", fileURLOf(b.dir), "-age-identity", b.identityFile, "-region", "global", "-copy-to"}
	code, out, errOut := b.run(t, append(args, filepath.Join(t.TempDir(), "copy"))...)
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, errOut, warning)
	must.RegexMatch(t, regexp.MustCompile(`(?m)^Missing Keys += all, the backup has no keyring$`), out)
	must.Eq(t, b.saved.ID, lastLine(out))

	code, out, errOut = b.run(t, append(args, filepath.Join(t.TempDir(), "copy"), "-json")...)
	must.Zero(t, code, must.Sprint(errOut))
	must.StrContains(t, errOut, warning)
	var got map[string]any
	must.NoError(t, json.Unmarshal([]byte(out), &got))
	must.Eq(t, false, got["HasKeyring"])
}

// A real restore takes the copy as its source, by the address that the command printed. The
// directory has a name that a URL has to escape, or looks like a backup.
func TestOperatorBackupCopy_Restore(t *testing.T) {
	b := newStoredBackup(t)
	for _, name := range []string{"copy of 100% #1", b.saved.ID} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), name)
			common := []string{"-region", "global", "-age-identity", b.identityFile, "-trusted-keys", b.trustedKeys}
			code, out, errOut := b.run(t, append(append(common, "-copy-to", dir), b.s3Args("s3://backups/norca/global/")...)...)
			must.Zero(t, code, must.Sprint(errOut))
			from := regexp.MustCompile(`file:///\S+`).FindString(out)
			must.NotEq(t, "", from)

			srv, client, addr := testServer(t, false, bootstrapServer(t.TempDir(), "new"))
			defer srv.Shutdown()
			testutil.WaitForLeader(t, srv.Agent.RPC)
			code, out, errOut = b.run(t, append(common, "-address", addr, "-from", from)...)
			must.Zero(t, code, must.Sprint(errOut))
			must.StrContains(t, out, "Restored the state of backup "+b.saved.ID)

			job, _, err := client.Jobs().Info("db", &api.QueryOptions{Namespace: "prod"})
			must.NoError(t, err)
			must.Eq(t, "db", *job.ID)
			variable, _, err := client.Variables().Read("app/config", nil)
			must.NoError(t, err)
			must.Eq(t, canary, variable.Items["password"])
		})
	}

	// The directory itself is a destination with one backup.
	dir := filepath.Join(t.TempDir(), "copy")
	args := []string{"-region", "global", "-age-identity", b.identityFile}
	code, _, errOut := b.run(t, append(args, "-from", fileURLOf(b.dir), "-copy-to", dir)...)
	must.Zero(t, code, must.Sprint(errOut))
	code, out, errOut := b.run(t, append(args, "-from", fileURLOf(dir), "-copy-to", filepath.Join(t.TempDir(), "again"))...)
	must.Zero(t, code, must.Sprint(errOut))
	must.Eq(t, b.saved.ID, lastLine(out))
}

// processEnv says to the test program that it is the command, with its arguments.
const processEnv = "NORCA_TEST_RESTORE_BOOTSTRAP_ARGS"

func TestOperatorBackupRestoreBootstrap_Process(t *testing.T) {
	if os.Getenv(processEnv) == "" {
		t.Skip("only run by start, in a process of its own")
	}
	var args []string
	must.NoError(t, json.Unmarshal([]byte(os.Getenv(processEnv)), &args))
	os.Exit((&OperatorBackupRestoreBootstrapCommand{Meta: Meta{Ui: &cli.BasicUi{Writer: os.Stdout, ErrorWriter: os.Stderr}}}).Run(args))
}

// process is the command in a process of its own, with a store that stops in an object.
type process struct {
	*exec.Cmd
	out strings.Builder

	// tmp is its directory for temporary files.
	tmp string

	// goOn has the store give the rest of the object.
	goOn func()
}

// start starts the command, and returns when the store has given the first bytes of an object.
// Without one the store does not stop. prepare may change the process.
func (b *storedBackup) start(t *testing.T, object string, prepare func(*process), args ...string) *process {
	t.Helper()
	reached, goOn := make(chan struct{}), make(chan struct{})
	upstream, err := url.Parse(b.s3.Endpoint())
	must.NoError(t, err)
	var once atomic.Bool
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.URL.Scheme, r.URL.Host, r.RequestURI = upstream.Scheme, upstream.Host, ""
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		if object != "" && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+object) {
			_, _ = io.CopyN(w, resp.Body, 100)
			w.(http.Flusher).Flush()
			if once.CompareAndSwap(false, true) {
				close(reached)
			}
			select {
			case <-goOn:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(store.Close)

	p := &process{tmp: t.TempDir(), goOn: sync.OnceFunc(func() { close(goOn) })}
	env, err := json.Marshal(append([]string{"-region", "global", "-age-identity", b.identityFile,
		"-from", "s3://backups/norca/global/", "-endpoint", store.URL, "-force-path-style", "-s3-region", "us-east-1"}, args...))
	must.NoError(t, err)
	p.Cmd = exec.Command(os.Args[0], "-test.run=^TestOperatorBackupRestoreBootstrap_Process$")
	p.Env = append(os.Environ(), processEnv+"="+string(env))
	for _, name := range tempDirVariables {
		p.Env = append(p.Env, name+"="+p.tmp)
	}
	p.Stdout, p.Stderr = &p.out, &p.out
	interruptible(p.Cmd)
	if prepare != nil {
		prepare(p)
	}
	must.NoError(t, p.Start())
	t.Cleanup(func() { _ = p.Process.Kill() })
	if object == "" {
		return p
	}
	select {
	case <-reached:
	case <-time.After(30 * time.Second):
		_ = p.Process.Kill()
		_ = p.Wait()
		t.Fatalf("the command did not get to %s: %s", object, p.out.String())
	}
	return p
}

// end waits for the end of the command and returns its output. However it ended, nothing is left
// in the directory for temporary files.
func (p *process) end(t *testing.T) string {
	t.Helper()
	_ = p.Wait()
	out := p.out.String()
	must.StrNotContains(t, out, canary)
	noFiles(t, p.tmp)
	return out
}

// An interrupt in the middle of the download ends the command, and leaves nothing of the backup.
func TestOperatorBackupCopy_Interrupt(t *testing.T) {
	b := newStoredBackup(t)
	for name, signal := range interrupts {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "copy")
			p := b.start(t, "keyring.age", nil, "-copy-to", dir)
			_, err := os.Stat(dir)
			must.NoError(t, err)
			must.NoError(t, signal(p.Cmd))
			out := p.end(t)
			must.StrContains(t, out, "Interrupted")
			must.One(t, p.ProcessState.ExitCode(), must.Sprint(out))
			_, err = os.Stat(dir)
			must.ErrorIs(t, err, fs.ErrNotExist)
		})
	}
}

// The decrypted state is on the disk while a cluster is restored. No end of the process leaves it
// there, and nobody else can open it before.
func TestOperatorBackupRestoreBootstrap_NothingLeft(t *testing.T) {
	b := newStoredBackup(t)
	ends := map[string]func(*process) error{"kill": func(p *process) error { return p.Process.Kill() }}
	for name, signal := range interrupts {
		ends[name] = func(p *process) error { return signal(p.Cmd) }
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			p := b.start(t, "keyring.age", nil, "-force") // the state is decrypted then
			unreachable(t, p.tmp)
			must.NoError(t, end(p))
			p.end(t)
			must.NotEq(t, 0, p.ProcessState.ExitCode())
		})
	}

	t.Run("an error", func(t *testing.T) {
		closed := httptest.NewServer(nil)
		closed.Close()
		p := b.start(t, "", nil, "-force", "-address", closed.URL)
		out := p.end(t)
		must.StrContains(t, out, "Downloaded and verified backup")
		must.StrContains(t, out, "Error restoring the keyring")
		must.One(t, p.ProcessState.ExitCode())

		// Closed by the command itself, not only by the end of the process.
		dir := setTempDir(t)
		code, _, errOut := b.run(t, append(b.s3Args("s3://backups/norca/global/"), "-region", "global",
			"-age-identity", b.identityFile, "-force", "-address", closed.URL)...)
		must.One(t, code)
		must.StrContains(t, errOut, "Error restoring the keyring")
		noFiles(t, dir)
	})

	t.Run("a restore", func(t *testing.T) {
		srv, _, addr := testServer(t, false, bootstrapServer(t.TempDir(), "new"))
		defer srv.Shutdown()
		testutil.WaitForLeader(t, srv.Agent.RPC)
		p := b.start(t, "", nil, "-address", addr)
		out := p.end(t)
		must.StrContains(t, out, "Restored the state of backup "+b.saved.ID)
		must.Zero(t, p.ProcessState.ExitCode(), must.Sprint(out))
	})
}

// The address of a copy names its directory, whatever characters that has.
func TestFileFrom(t *testing.T) {
	ci.Parallel(t)
	const id = "20261024T140000Z-1834567"
	dirs := []string{"/srv/copy", "/srv/copy of 100% #1?", "/srv/" + id}
	if runtime.GOOS == "windows" {
		dirs = []string{`C:\copy`, `C:\copy of 100% #1`, `\\server\share\copy`, `C:\` + id}
	}
	for _, dir := range dirs {
		from := fileFrom(dir, "2026/10/24/"+id)
		dcfg, got, err := parseBackupURL(from)
		must.NoError(t, err, must.Sprint(from))
		must.Eq(t, id, got)
		must.Eq(t, dir, dcfg.Path, must.Sprint(from))
	}
	abs, err := filepath.Abs("copy")
	must.NoError(t, err)
	must.Eq(t, fileFrom(abs, "2026"), fileFrom("copy", "2026"))
}

// A job can't write a last line of its own, nor clear the terminal.
func TestFormatBackupCopy(t *testing.T) {
	ci.Parallel(t)
	bad := "web\n20200101T000000Z-1"
	out := formatBackupCopy(&backupCopy{ID: "20261024T140000Z-1834567", EphemeralDiskJobs: []*ephemeralDiskJob{
		{Namespace: bad, JobID: bad, TaskGroup: bad, Sticky: true},
	}}, "file:///copy/")
	must.Eq(t, 3, strings.Count(out, `"web\n20200101T000000Z-1"`))
	must.Eq(t, "20261024T140000Z-1834567", lastLine(out))
}

func TestPrintable(t *testing.T) {
	ci.Parallel(t)
	for in, expected := range map[string]string{
		"web":           "web",
		"grüße 1/2":     "grüße 1/2",
		"a\x1b[2Jb":     `"a\x1b[2Jb"`,
		"a\n20261024":   `"a\n20261024"`,
		`say "hello"`:   `"say \"hello\""`,
		"right\u202eto": `"right\u202eto"`,
	} {
		must.Eq(t, expected, printable(in))
	}
}
