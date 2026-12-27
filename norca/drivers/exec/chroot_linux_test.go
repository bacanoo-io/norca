// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package exec

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/lib/chroot"
	ctestutils "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/drivers/shared/capabilities"
	"github.com/bacanoo-io/norca/norca/drivers/shared/executor"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	basePlug "github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dtestutil "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

// testTask is a task of the driver with its default configuration.
type testTask struct {
	*drivers.TaskConfig
	harness *dtestutil.DriverHarness
	log     *dtestutil.Log // of the driver
}

func newTask(t *testing.T, config *Config) *testTask {
	ci.Parallel(t)
	return newSerialTask(t, config)
}

// newSerialTask is newTask for a test that sets the environment.
func newSerialTask(t *testing.T, config *Config) *testTask {
	ctestutils.ExecCompatible(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	logger, log := dtestutil.NewLog()
	harness := dtestutil.NewDriverHarness(t, NewExecDriver(ctx, logger))
	if config == nil {
		config = &Config{}
	}
	if config.DefaultModePID == "" {
		config.DefaultModePID = executor.IsolationModePrivate
	}
	if config.DefaultModeIPC == "" {
		config.DefaultModeIPC = executor.IsolationModePrivate
	}
	if config.AllowCaps == nil {
		config.AllowCaps = capabilities.NomadDefaults().Slice(false)
	}
	var data []byte
	must.NoError(t, basePlug.MsgPackEncode(&data, config))
	must.NoError(t, harness.SetConfig(&basePlug.Config{PluginConfig: data}))

	allocID := uuid.Generate()
	task := &drivers.TaskConfig{AllocID: allocID, ID: uuid.Generate(), Name: "web", Resources: testResources(allocID, "web")}
	t.Cleanup(harness.MkAllocDir(task, false))
	return &testTask{TaskConfig: task, harness: harness, log: log}
}

// start starts the script in the task.
func (task *testTask) start(t *testing.T, tc *TaskConfig, script string) error {
	tc.Command = "/bin/bash"
	tc.Args = []string{"-c", script}
	must.NoError(t, task.EncodeConcreteDriverConfig(tc))
	_, _, err := task.harness.StartTask(task.TaskConfig)
	t.Cleanup(func() { _ = task.harness.DestroyTask(task.ID, true) })
	return err
}

// run runs the script in the task, and returns the lines it writes.
func (task *testTask) run(t *testing.T, tc *TaskConfig, script string) []string {
	must.NoError(t, task.start(t, tc, "{ "+script+"\n} > /alloc/data/out 2>&1"))
	ch, err := task.harness.WaitTask(context.Background(), task.ID)
	must.NoError(t, err)
	select {
	case <-ch:
	case <-time.After(20 * time.Second):
		t.Fatal("the task does not end")
	}
	out, err := os.ReadFile(filepath.Join(task.TaskDir().SharedAllocDir, "data", "out"))
	must.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(out)), "\n")
}

// addHost adds files of the node to the chroot of the task.
func (task *testTask) addHost(t *testing.T, entries map[string]string, agentConfig ...string) {
	mounts, err := chroot.Mounts(entries, filepath.Dir(task.AllocDir), agentConfig)
	must.NoError(t, err)
	task.Mounts = append(task.Mounts, mounts...)
}

// Nothing that a task does changes a file of the node, not even as root.
func TestExecDriver_ChrootReadOnly(t *testing.T) {
	ctestutils.RequireCgroupsWritable(t)
	for _, user := range []string{"", "root"} {
		t.Run("user "+user, func(t *testing.T) {
			task := newTask(t, nil)
			task.User = user
			host := t.TempDir()
			tool := filepath.Join(host, "tool")
			must.NoError(t, os.WriteFile(tool, []byte("tool"), 0o666))
			must.NoError(t, os.Chmod(tool, 0o666))
			must.NoError(t, os.Mkdir(filepath.Join(host, "sub"), 0o777))
			must.NoError(t, os.Chmod(filepath.Join(host, "sub"), 0o777))
			must.NoError(t, unix.Mknod(filepath.Join(host, "null"), unix.S_IFCHR|0o666, int(unix.Mkdev(1, 3))))
			must.NoError(t, os.Chmod(filepath.Join(host, "null"), 0o666))
			sub := filepath.Join(host, "mounted")
			must.NoError(t, os.Mkdir(sub, 0o777))
			must.NoError(t, unix.Mount("tmpfs", sub, "tmpfs", 0, ""))
			t.Cleanup(func() { _ = unix.Unmount(sub, unix.MNT_DETACH) })
			must.NoError(t, os.WriteFile(filepath.Join(sub, "file"), nil, 0o666))
			task.addHost(t, map[string]string{host: "/opt/host", tool: "/opt/tool"})

			out := task.run(t, &TaskConfig{}, `
cat /opt/host/tool /opt/tool; echo
for f in /opt/host/tool /opt/tool /opt/host/sub/new /opt/host/mounted/file; do
	(echo changed >> $f) 2>/dev/null && echo "wrote $f"
done
(echo x > /opt/host/null) 2>/dev/null && echo "opened a device"
[ -e /opt/host/mounted/file ] && echo "has what is mounted there"
exit 0`)
			must.Eq(t, []string{"tooltool", "has what is mounted there"}, out)
			b, err := os.ReadFile(tool)
			must.NoError(t, err)
			must.Eq(t, "tool", string(b))
		})
	}
}

// No task reads the configuration of the agent, whatever the modes of its files are.
func TestExecDriver_ChrootAgentConfig(t *testing.T) {
	ctestutils.RequireCgroupsWritable(t)
	for _, user := range []string{"", "root"} {
		t.Run("user "+user, func(t *testing.T) {
			task := newTask(t, nil)
			task.User = user
			host := t.TempDir()
			must.NoError(t, os.Chmod(host, 0o755))
			for _, dir := range []string{"agent", "real"} {
				must.NoError(t, os.Mkdir(filepath.Join(host, dir), 0o755))
				must.NoError(t, os.WriteFile(filepath.Join(host, dir, dir+".hcl"), []byte("a secret"), 0o644))
			}
			must.NoError(t, os.WriteFile(filepath.Join(host, "other"), []byte("other"), 0o644))
			link := filepath.Join(host, "agent", "link.hcl")
			must.NoError(t, os.Symlink("../real/real.hcl", link))
			agent := filepath.Join(host, "agent", "agent.hcl")
			task.addHost(t, map[string]string{host: "/opt/host", agent: "/opt/agent.hcl"}, agent, link)
			out := task.run(t, &TaskConfig{}, `cd /opt
for f in host/other host/agent/* host/real/* agent.hcl; do [ -e "$f" ] && echo "$f: $(< "$f")"; done; exit 0`)
			must.Eq(t, []string{"host/other: other"}, out)
		})
	}
}

// Root in a task can mount the files of the node again, to write to them, only with a capability
// that the operator allows and the job names.
func TestExecDriver_ChrootMountAgain(t *testing.T) {
	ctestutils.RequireCgroupsWritable(t)
	const script = `export PATH=/opt/usr/bin LD_LIBRARY_PATH=/opt/usr/lib/x86_64-linux-gnu
mount -o remount,bind,rw /opt/host
unshare -m mount -o remount,bind,rw /opt/host
unshare -Um --map-root-user mount -o remount,bind,rw /opt/host
(echo changed > /opt/host/file) 2>/dev/null
exit 0`
	const reason = "cannot mount anything"
	all := capabilities.Supported().Slice(false)
	for _, tc := range []struct {
		name    string
		allow   []string
		add     []string
		changed bool
	}{
		{name: "not named", allow: all},
		{name: "another one named", allow: all, add: []string{"net_admin"}},
		{name: "named", allow: []string{"sys_admin"}, add: []string{"CAP_SYS_ADMIN"}, changed: true},
		{name: "all", allow: []string{"all"}, add: []string{"all"}, changed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := newTask(t, &Config{AllowCaps: tc.allow})
			task.User = "root"
			host := t.TempDir()
			must.NoError(t, os.WriteFile(filepath.Join(host, "file"), []byte("host\n"), 0o666))
			task.addHost(t, map[string]string{host: "/opt/host", "/usr": "/opt/usr"})
			out := task.run(t, &TaskConfig{CapAdd: tc.add}, script)
			must.SliceNotContainsFunc(t, out, "not found", strings.Contains)
			b, err := os.ReadFile(filepath.Join(host, "file"))
			must.NoError(t, err)
			must.Eq(t, tc.changed, string(b) == "changed\n", must.Sprint(out))
			must.Eq(t, !tc.changed, strings.Contains(task.log.String(), reason))
		})
	}

	t.Run("not root", func(t *testing.T) {
		task := newTask(t, nil)
		task.run(t, &TaskConfig{}, "exit 0")
		must.StrNotContains(t, task.log.String(), reason)
	})
}

// The capability to pass all checks for reading gives root in a task more than what it sees: it
// has it only when the operator allows it and the job names it. The file is in one file system
// with a volume of the task, as it often is on a node.
func TestExecDriver_ChrootFileOfNode(t *testing.T) {
	ctestutils.RequireCgroupsWritable(t)
	self, err := os.Executable()
	must.NoError(t, err)
	all := capabilities.Supported().Slice(false)
	for _, tc := range []struct {
		name    string
		allow   []string
		add     []string
		changed bool
	}{
		{name: "not named", allow: all},
		{name: "another one named", allow: all, add: []string{"net_admin"}},
		{name: "named", allow: []string{"dac_read_search"}, add: []string{"dac_read_search"}, changed: true},
		{name: "all", allow: []string{"all"}, add: []string{"all"}, changed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := newTask(t, &Config{AllowCaps: tc.allow})
			task.User = "root"
			node := t.TempDir()
			must.NoError(t, unix.Mount("tmpfs", node, "tmpfs", 0, ""))
			t.Cleanup(func() { _ = unix.Unmount(node, unix.MNT_DETACH) })
			host, volume := filepath.Join(node, "host"), filepath.Join(node, "volume")
			must.NoError(t, os.Mkdir(host, 0o755))
			must.NoError(t, os.Mkdir(volume, 0o755))
			must.NoError(t, os.WriteFile(filepath.Join(host, "file"), []byte("host"), 0o644))
			task.addHost(t, map[string]string{host: "/opt/host", "/usr": "/opt/usr", filepath.Dir(self): "/opt/test"})
			task.Mounts = append(task.Mounts, &drivers.MountConfig{TaskPath: "/volume", HostPath: volume})

			out := task.run(t, &TaskConfig{CapAdd: tc.add}, "export LD_LIBRARY_PATH=/opt/usr/lib/x86_64-linux-gnu "+helperEnv+"=1; "+
				"/opt/test/"+filepath.Base(self)+" -test.run '^TestHelper_ChangeFileOfNode$' -test.v")
			must.SliceContainsFunc(t, out, "--- PASS: TestHelper_ChangeFileOfNode", strings.Contains, must.Sprint(out))
			b, err := os.ReadFile(filepath.Join(host, "file"))
			must.NoError(t, err)
			must.Eq(t, tc.changed, string(b) == "changed", must.Sprint(out))
		})
	}
}

// Root has the capabilities that reach the node only when the job names them. The one to trace is
// among them where the task sees the processes of the node.
func TestExecDriver_RootCapabilities(t *testing.T) {
	ctestutils.RequireCgroupsWritable(t)
	const private, host = executor.IsolationModePrivate, executor.IsolationModeHost
	bits := map[string]int{
		"CAP_DAC_READ_SEARCH": unix.CAP_DAC_READ_SEARCH, "CAP_SYS_ADMIN": unix.CAP_SYS_ADMIN, "CAP_SYS_BOOT": unix.CAP_SYS_BOOT,
		"CAP_SYS_MODULE": unix.CAP_SYS_MODULE, "CAP_SYS_PTRACE": unix.CAP_SYS_PTRACE, "CAP_SYS_RAWIO": unix.CAP_SYS_RAWIO,
	}
	node := []string{"CAP_DAC_READ_SEARCH", "CAP_SYS_ADMIN", "CAP_SYS_BOOT", "CAP_SYS_MODULE", "CAP_SYS_RAWIO"}
	nodeHost := append(slices.Clone(node), "CAP_SYS_PTRACE")
	for _, tc := range []struct {
		name             string
		pidMode, ofTask  string // the default of the plugin, and what the job says
		allow, add, lack []string
	}{
		{"own processes", private, "", []string{"all"}, nil, node},
		{"named", private, "", []string{"all"}, []string{"sys_rawio", "sys_boot"}, []string{"CAP_DAC_READ_SEARCH", "CAP_SYS_ADMIN", "CAP_SYS_MODULE"}},
		{"all", private, "", []string{"all"}, []string{"all"}, nil},
		{"processes of the node by the job", private, host, []string{"all"}, nil, nodeHost},
		{"processes of the node by default", host, "", []string{"all"}, nil, nodeHost},
		{"own processes by the job", host, private, []string{"all"}, nil, node},
		{"processes of the node, named", private, host, []string{"sys_ptrace"}, []string{"sys_ptrace"}, node},
		{"processes of the node, all", private, host, []string{"all"}, []string{"all"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := newTask(t, &Config{AllowCaps: tc.allow, DefaultModePID: tc.pidMode, AllowHostModePID: true})
			task.User = "root"
			out := task.run(t, &TaskConfig{CapAdd: tc.add, ModePID: tc.ofTask},
				`while read -r key value; do [ "$key" = CapBnd: ] && echo "$value"; done < /proc/self/status`)
			must.Len(t, 1, out)
			caps, err := strconv.ParseUint(out[0], 16, 64)
			must.NoError(t, err)
			_, logged, _ := strings.Cut(task.log.String(), "without some capabilities")
			logged, _, _ = strings.Cut(logged, "\n")
			for name, bit := range bits {
				lacks := slices.Contains(tc.lack, name)
				must.Eq(t, lacks, caps&(1<<bit) == 0, must.Sprint(name))
				must.Eq(t, lacks, strings.Contains(logged, name), must.Sprint(name, " in the log"))
			}
		})
	}
}

const helperEnv = "NORCA_TEST_IN_TASK"

// TestHelper_ChangeFileOfNode is what the task of TestExecDriver_ChrootFileOfNode runs.
func TestHelper_ChangeFileOfNode(t *testing.T) {
	if os.Getenv(helperEnv) == "" {
		t.Skip("only in a task")
	}
	handle, _, err := unix.NameToHandleAt(unix.AT_FDCWD, "/opt/host/file", 0)
	must.NoError(t, err)
	volume, err := unix.Open("/volume", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	must.NoError(t, err)
	file, err := unix.OpenByHandleAt(volume, handle, unix.O_WRONLY|unix.O_TRUNC)
	if err != nil {
		must.ErrorIs(t, err, unix.EPERM)
		return
	}
	_, err = unix.Write(file, []byte("changed"))
	must.NoError(t, err)
}

// A program of the node with the rights of its owner gives a task none.
func TestExecDriver_ChrootSetuid(t *testing.T) {
	ctestutils.RequireCgroupsWritable(t)
	task := newTask(t, nil)
	host := t.TempDir()
	must.NoError(t, exec.Command("cp", "/usr/bin/stat", "/usr/bin/cat", host).Run())
	must.NoError(t, os.Chmod(filepath.Join(host, "cat"), 0o755|os.ModeSetuid))
	task.addHost(t, map[string]string{host: "/opt/host"})
	out := task.run(t, &TaskConfig{}, `/opt/host/cat /proc/self/status | while read -r key values; do
	[ "$key" = Uid: ] && echo $values
done`)
	must.Eq(t, []string{"65534 65534 65534 65534"}, out)
}

// The files that belong to other tasks are not to be found through the chroot.
func TestExecDriver_ChrootHidesAllocations(t *testing.T) {
	ctestutils.RequireCgroupsWritable(t)
	t.Setenv("TMPDIR", t.TempDir()) // whose parent no other test mounts something in
	task := newSerialTask(t, nil)
	data := filepath.Dir(task.AllocDir)
	must.NoError(t, os.WriteFile(filepath.Join(data, "other"), nil, 0o644))
	task.addHost(t, map[string]string{filepath.Dir(data): "/opt/host"})
	out := task.run(t, &TaskConfig{}, fmt.Sprintf(`cd /opt/host/%s && echo there: *`, filepath.Base(data)))
	must.Eq(t, []string{"there: *"}, out)
}

// A file that the job puts below a directory of the node is refused before the start.
func TestExecDriver_ChrootHiddenFile(t *testing.T) {
	task := newTask(t, nil)
	task.addHost(t, map[string]string{t.TempDir(): "/opt/host"})
	dir := filepath.Join(task.TaskDir().Dir, "opt", "host")
	must.NoError(t, os.MkdirAll(dir, 0o755))
	must.NoError(t, os.WriteFile(filepath.Join(dir, "app.conf"), nil, 0o644))
	must.ErrorContains(t, task.start(t, &TaskConfig{}, "exit 0"), "would not see its file /opt/host/app.conf")
}

func TestExecDriver_DefaultCapabilities(t *testing.T) {
	ctestutils.RequireCgroupsWritable(t)
	const none = "0000000000000000"
	const bind = "0000000000000400"
	for _, tc := range []struct {
		name string
		add  []string
		drop []string
		exp  string
	}{
		{name: "none", exp: none},
		{name: "add", add: []string{"net_bind_service"}, exp: bind},
		{name: "add and drop", add: []string{"net_bind_service"}, drop: []string{"all"}, exp: bind},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := newTask(t, nil)
			out := task.run(t, &TaskConfig{CapAdd: tc.add, CapDrop: tc.drop}, `while read -r key value; do
	case $key in Cap*) echo $value;; esac
done < /proc/self/status`)
			must.Eq(t, []string{tc.exp, tc.exp, tc.exp, tc.exp, tc.exp}, out)
		})
	}
}
