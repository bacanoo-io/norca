// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package shim

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/resources/process"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/shoenig/go-landlock"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

// testTask is a task that runs as Start runs it, but in no cgroup, so also on a host without
// cgroups v2.
type testTask struct {
	env  *Environment
	opts *Options
	out  *os.File // the reading end of the output
}

func newTestTask(t *testing.T, command string, args ...string) *testTask {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("the sandbox is made by root")
	}
	if !landlock.Available() {
		t.Skip("the kernel has no landlock")
	}

	const user = "norca:80000"
	uid, gid, _, err := dynamic.LookupUser(user)
	must.NoError(t, err)
	alloc, err := os.MkdirTemp("", "exec2-")
	must.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(alloc) })
	must.NoError(t, os.Chmod(alloc, 0o755))
	dir := filepath.Join(alloc, "web")
	for _, d := range []string{"web/local", "web/tmp", "web/private", "alloc/logs"} {
		must.NoError(t, os.MkdirAll(filepath.Join(alloc, d), 0o755))
	}
	for _, d := range []string{"web/local", "web/tmp", "alloc/logs"} {
		must.NoError(t, os.Chown(filepath.Join(alloc, d), uid, gid))
	}
	pipe := filepath.Join(alloc, "alloc/logs/out")
	must.NoError(t, syscall.Mkfifo(pipe, 0o600))
	must.NoError(t, os.Chown(pipe, uid, gid))
	out, err := os.OpenFile(pipe, os.O_RDWR, 0)
	must.NoError(t, err)
	t.Cleanup(func() { _ = out.Close() })

	// Some default paths of the library cannot be unveiled in a container, so none is used
	unveil := []string{"rwxc:" + filepath.Join(dir, "local"), "rw:/dev/null", "r:/proc"}
	for _, path := range []string{"/bin", "/usr", "/lib", "/lib64"} {
		if _, err := os.Stat(path); err == nil {
			unveil = append(unveil, "rx:"+path)
		}
	}
	return &testTask{
		env: &Environment{
			User: user, OutPipe: pipe, ErrPipe: pipe, TaskDir: dir,
			StatusFile: filepath.Join(dir, "private", "status"),
			Env:        map[string]string{"PATH": "/usr/bin:/bin"},
		},
		opts: &Options{Command: command, Arguments: args, UnveilPaths: unveil},
		out:  out,
	}
}

// run runs the task to its end and returns its exit code and output.
func (task *testTask) run(t *testing.T) (int, string) {
	t.Helper()
	e := New(task.env, task.opts).(*exe)
	uid, gid, home, err := dynamic.LookupUser(task.env.User)
	must.NoError(t, err)
	vars, err := environmentFile(e.environ(home))
	must.NoError(t, err)
	defer func() { _ = vars.Close() }()
	status, err := process.CreateStatus(e.env.StatusFile)
	must.NoError(t, err)
	defer func() { _ = status.Close() }()
	cmd, err := e.prepare(vars, status, 0, uid, gid)
	must.NoError(t, err)
	cmd.SysProcAttr.UseCgroupFD = false
	_ = cmd.Run()
	return cmd.ProcessState.ExitCode(), task.output(t)
}

func (task *testTask) output(t *testing.T) string {
	t.Helper()
	must.NoError(t, task.out.SetReadDeadline(time.Now().Add(200*time.Millisecond)))
	b, err := io.ReadAll(task.out)
	must.ErrorIs(t, err, os.ErrDeadlineExceeded)
	return string(b)
}

// The programs that build the sandbox run as root. They are those of the host, whatever the
// PATH of the task says, and nothing of the environment of the task reaches them.
func TestPrepare_Helpers(t *testing.T) {
	e := New(&Environment{
		Net: "/var/run/netns/x", TaskDir: "/alloc/web",
		Env: map[string]string{"PATH": "/alloc/web/local", "GODEBUG": "x=1", "SECRET": "word"},
	}, &Options{Command: "true"}).(*exe)
	vars, err := environmentFile(nil)
	must.NoError(t, err)
	defer func() { _ = vars.Close() }()
	cmd, err := e.prepare(vars, vars, 0, 80000, 80000)
	must.NoError(t, err)

	must.True(t, filepath.IsAbs(cmd.Path))
	must.Eq(t, "nsenter", filepath.Base(cmd.Path))
	unshare := cmd.Args[slices.Index(cmd.Args, "--")+1]
	must.True(t, filepath.IsAbs(unshare), must.Sprint(unshare))
	must.Eq(t, "unshare", filepath.Base(unshare))
	must.Eq(t, helperEnv, cmd.Env)
	must.StrNotContains(t, strings.Join(cmd.Args, " "), "word")
}

func TestStart_ProgramOfTheTask(t *testing.T) {
	task := newTestTask(t, "id", "-u")
	local := filepath.Join(task.env.TaskDir, "local")
	for _, name := range []string{"nsenter", "unshare"} {
		must.NoError(t, os.WriteFile(filepath.Join(local, name),
			[]byte("#!/bin/sh\necho used > "+local+"/proof\n"), 0o755))
	}
	task.env.Net = "/proc/self/ns/net"
	task.env.Env["PATH"] = local + ":/usr/bin:/bin"

	code, out := task.run(t)
	must.Eq(t, 0, code, must.Sprint(out))
	must.Eq(t, "80000\n", out)
	must.FileNotExists(t, filepath.Join(local, "proof"))
}

// The command has the environment of the task, and is looked up in its PATH.
func TestStart_Environment(t *testing.T) {
	task := newTestTask(t, "show")
	local := filepath.Join(task.env.TaskDir, "local")
	must.NoError(t, os.WriteFile(filepath.Join(local, "show"), []byte("#!/bin/sh\nenv; ls /proc/self/fd\n"), 0o755))
	task.env.Env["PATH"] = local + ":/usr/bin:/bin"
	task.env.Env["NORCA_TASK_DIR"] = "/"
	task.env.Env["TEXT"] = "a=b\nc"
	task.env.Env["EMPTY"] = ""
	task.env.Env["LD_PRELOAD"] = "/x.so"

	code, out := task.run(t)
	must.Eq(t, 0, code, must.Sprint(out))
	for _, line := range []string{
		"PATH=" + local + ":/usr/bin:/bin", "NORCA_TASK_DIR=/", "TEXT=a=b\nc", "EMPTY=",
		"USER=norca:80000", "HOME=" + dynamic.Home, "TMPDIR=" + filepath.Join(task.env.TaskDir, "tmp"),
	} {
		must.StrContains(t, out, line+"\n")
	}
	must.StrNotContains(t, out, "LD_PRELOAD")

	// ls has its standard files and the directory that it reads
	must.StrHasSuffix(t, "\n0\n1\n2\n3\n", out)
}

func TestStart_NoLogs(t *testing.T) {
	task := newTestTask(t, "sh", "-c", "echo text; cat /dev/null")
	task.env.OutPipe, task.env.ErrPipe = os.DevNull, os.DevNull
	task.opts.UnveilPaths = slices.DeleteFunc(task.opts.UnveilPaths, func(p string) bool { return p == "rw:/dev/null" })
	code, _ := task.run(t)
	must.Eq(t, 0, code)
}

// The exit status is left for a client that restarts, also of a command that did not start.
func TestStart_ExitStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		command string
		args    []string
		exp     int
	}{
		"exit":      {"sh", []string{"-c", "exit 7"}, 7},
		"signal":    {"sh", []string{"-c", "kill -TERM $$"}, 143},
		"missing":   {"no-such-program", nil, 127},
		"no format": {"broken", nil, 127},
	} {
		t.Run(name, func(t *testing.T) {
			task := newTestTask(t, tc.command, tc.args...)
			local := filepath.Join(task.env.TaskDir, "local")
			must.NoError(t, os.WriteFile(filepath.Join(local, "broken"), []byte("\x7fELF"), 0o755))
			task.env.Env["PATH"] = local + ":/usr/bin:/bin"
			code, out := task.run(t)
			must.Eq(t, tc.exp, code, must.Sprint(out))
			text, err := os.ReadFile(task.env.StatusFile)
			must.NoError(t, err)
			must.Eq(t, strconv.Itoa(tc.exp), string(text))
		})
	}
}

// The command, of the same user, reaches neither the memory nor the files of the shim, the first
// process of the task, which writes the exit status.
func TestStart_ShimIsProtected(t *testing.T) {
	task := newTestTask(t, "sh", "-c", "cat /proc/$$/maps > /dev/null && echo own; cat /proc/1/maps || echo refused; echo 0 > /proc/1/fd/4 || exit 9")
	task.opts.UnveilPaths = append(task.opts.UnveilPaths, "w:"+filepath.Dir(task.env.StatusFile))
	code, out := task.run(t)
	must.Eq(t, 9, code, must.Sprint(out))
	must.StrContains(t, out, "own\n")
	must.StrContains(t, out, "refused\n")
}

// An operator can allow root. It is held by the sandbox as any other user.
func TestStart_Root(t *testing.T) {
	task := newTestTask(t, "sh", "-c", `id -u
while read -r key value; do case $key in Cap*) echo $value;; esac; done < /proc/self/status
mknod local/disk b 7 0 2>/dev/null && echo "made a device"
exit 0`)
	task.env.User = "root"
	must.NoError(t, os.Chown(filepath.Join(task.env.TaskDir, "local"), 0, 0))
	code, out := task.run(t)
	must.Eq(t, 0, code, must.Sprint(out))
	const none = "0000000000000000\n"
	must.Eq(t, "0\n"+strings.Repeat(none, 5), out)
}

// A process of a cgroup with limited devices opens /dev/null, and not other devices.
func TestLimitDevices(t *testing.T) {
	if os.Geteuid() != 0 || !cgutil.UseV2 {
		t.Skip("needs root and cgroups v2")
	}
	cgroup := filepath.Join("/sys/fs/cgroup", "devices-"+uuid.Short())
	must.NoError(t, os.Mkdir(cgroup, 0o755))
	t.Cleanup(func() { _ = os.Remove(cgroup) })
	device := filepath.Join(t.TempDir(), "kmsg")
	must.NoError(t, syscall.Mknod(device, syscall.S_IFCHR|0o600, int(unix.Mkdev(1, 11))))

	open := func(path string) error {
		dir, err := os.Open(cgroup)
		must.NoError(t, err)
		defer func() { _ = dir.Close() }()
		cmd := exec.Command("head", "-c", "0", path)
		cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(dir.Fd())}
		return cmd.Run()
	}
	must.NoError(t, open(device))
	must.NoError(t, limitDevices(cgroup))
	must.Error(t, open(device))
	must.NoError(t, open("/dev/null"))
}

// A command never has the value of the agent, which is often protected.
func TestStart_OOMScoreAdj(t *testing.T) {
	const file = "/proc/self/oom_score_adj"
	before, err := os.ReadFile(file)
	must.NoError(t, err)
	defer func() { _ = os.WriteFile(file, before, 0) }()
	for _, tc := range []struct{ agent, task, exp int }{
		{-1000, 0, 0}, {-1000, 500, 500}, {-500, -900, 0}, {300, 200, 300},
	} {
		if err := os.WriteFile(file, []byte(strconv.Itoa(tc.agent)), 0); err != nil {
			t.Skipf("oom_score_adj cannot be lowered here: %v", err)
		}
		task := newTestTask(t, "cat", file)
		task.opts.OOMScoreAdj = tc.task
		code, out := task.run(t)
		must.Eq(t, 0, code, must.Sprint(out))
		must.Eq(t, strconv.Itoa(tc.exp)+"\n", out, must.Sprintf("%+v", tc))
	}
}

func TestEnviron(t *testing.T) {
	given := map[string]string{"A": "1", "EMPTY": "", "USER": "x", "NORCA_TASK_DIR": "/srv/local"}
	e := &exe{env: &Environment{User: "norca:80001", TaskDir: "/alloc/web", Env: given}}
	vars := e.environ("/nonexistent")
	slices.Sort(vars)
	must.Eq(t, []string{
		"A=1", "EMPTY=", "HOME=/nonexistent", "NORCA_TASK_DIR=/srv/local", "TMPDIR=/alloc/web/tmp", "USER=norca:80001",
	}, vars)
	must.Eq(t, "x", given["USER"], must.Sprint("the configuration of the task is not changed"))
}
