// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package shim

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/shoenig/go-landlock"
	"github.com/shoenig/test/must"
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
			Env: map[string]string{"PATH": "/usr/bin:/bin"},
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
	cmd, err := e.prepare(context.Background(), vars, 0, uid, gid)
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
	cmd, err := e.prepare(context.Background(), vars, 0, 80000, 80000)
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
