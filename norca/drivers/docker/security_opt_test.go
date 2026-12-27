// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package docker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

func TestSecurityOpts(t *testing.T) {
	ci.Parallel(t)
	top, err := filepath.EvalSymlinks(t.TempDir())
	must.NoError(t, err)
	alloc, host := filepath.Join(top, "id"), filepath.Join(top, "host")
	local, shared := filepath.Join(alloc, "web", "local"), filepath.Join(alloc, "alloc")
	for _, dir := range []string{host, local, shared, filepath.Join(alloc, "db", "secrets")} {
		must.NoError(t, os.MkdirAll(dir, 0o755))
	}
	for _, path := range []string{
		filepath.Join(local, "p.json"), filepath.Join(shared, "p.json"), filepath.Join(host, "p.json"), filepath.Join(alloc, "db", "secrets", "p.json"),
	} {
		must.NoError(t, os.WriteFile(path, []byte("{ \"a\": 1 }\n"), 0o600))
	}
	must.NoError(t, os.WriteFile(filepath.Join(host, "secret"), []byte("hunter2"), 0o600))
	must.NoError(t, os.WriteFile(filepath.Join(host, "large"), []byte(`"`+strings.Repeat("x", maxSeccompProfile)+`"`), 0o600))
	must.NoError(t, unix.Mkfifo(filepath.Join(host, "fifo"), 0o600))
	must.NoError(t, unix.Mkfifo(filepath.Join(local, "fifo"), 0o600))
	must.NoError(t, os.Symlink(filepath.Join(host, "p.json"), filepath.Join(local, "host.json")))
	must.NoError(t, os.Symlink("p.json", filepath.Join(host, "link.json")))
	task := &drivers.TaskConfig{Name: "web", AllocDir: alloc}

	const profile = `seccomp={"a":1}`
	for _, c := range []struct {
		opt                 string
		privileged, volumes bool
		want                string
		err                 string
	}{
		{opt: "no-new-privileges", want: "no-new-privileges"},
		{opt: "no-new-privileges:true", want: "no-new-privileges:true"},
		{opt: "no-new-privileges=TRUE", want: "no-new-privileges=TRUE"},
		{opt: "no-new-privileges=1", want: "no-new-privileges=1"},
		{opt: "apparmor=docker-default", want: "apparmor=docker-default"},
		{opt: "apparmor:docker-default", want: "apparmor:docker-default"},
		{opt: "x", err: "invalid security_opt"},
		{opt: "seccomp", err: "invalid security_opt"},
		{opt: "disable", err: "invalid security_opt"},

		// Whatever is not known to weaken nothing
		{opt: "no-new-privileges=false", err: "allow_privileged"},
		{opt: "no-new-privileges:0", err: "allow_privileged"},
		{opt: "no-new-privileges=", err: "allow_privileged"},
		{opt: "no-new-privileges =true", err: "allow_privileged"},
		{opt: "apparmor=other", err: "allow_privileged"},
		{opt: "apparmor:other", err: "allow_privileged"},
		{opt: "apparmor=Docker-Default", err: "allow_privileged"},
		{opt: "apparmor=", err: "allow_privileged"},
		{opt: "AppArmor=docker-default", err: "allow_privileged"},
		{opt: "label=type:container_t", err: "allow_privileged"},
		{opt: "label:type:container_t", err: "allow_privileged"},
		{opt: "label=level:s0:c1,c2", err: "allow_privileged"},
		{opt: "label=user:system_u", err: "allow_privileged"},
		{opt: "label=role:system_r", err: "allow_privileged"},
		{opt: "label=filetype:container_file_t", err: "allow_privileged"},
		{opt: "Label=Disable", err: "allow_privileged"},
		{opt: "writable-cgroups=true", err: "allow_privileged"},
		{opt: "writable-cgroups:true", err: "allow_privileged"},
		{opt: "Seccomp=unconfined", err: "allow_privileged"},
		{opt: "SECCOMP=builtin", err: "allow_privileged"},
		{opt: "credentialspec=file://a.json", err: "allow_privileged"},
		{opt: "of-the-future=x", err: "allow_privileged"},
		{opt: "apparmor=other", privileged: true, want: "apparmor=other"},
		{opt: "label=type:container_t", privileged: true, want: "label=type:container_t"},
		{opt: "no-new-privileges=false", privileged: true, want: "no-new-privileges=false"},
		{opt: "of-the-future=x", privileged: true, want: "of-the-future=x"},

		{opt: "seccomp=unconfined", err: "allow_privileged"},
		{opt: "seccomp:unconfined", err: "allow_privileged"},
		{opt: "seccomp= Unconfined", err: "allow_privileged"},
		{opt: "apparmor=unconfined", err: "allow_privileged"},
		{opt: "apparmor:unconfined", err: "allow_privileged"},
		{opt: "systempaths=unconfined", err: "allow_privileged"},
		{opt: "label=disable", err: "allow_privileged"},
		{opt: "label:disable", err: "allow_privileged"},
		{opt: "seccomp=unconfined", privileged: true, want: "seccomp=unconfined"},
		{opt: "apparmor:unconfined", privileged: true, want: "apparmor:unconfined"},
		{opt: "label=disable", privileged: true, want: "label=disable"},

		{opt: "seccomp=builtin", want: "seccomp=builtin"},
		{opt: "seccomp:builtin", want: "seccomp:builtin"},

		// A profile of the job
		{opt: `seccomp={ "a": 1 }`, err: "allow_seccomp_profiles"},
		{opt: `seccomp:{ "a": 1 }`, err: "allow_seccomp_profiles"},
		{opt: "seccomp=local/p.json", volumes: true, err: "allow_seccomp_profiles"},
		{opt: "seccomp=../alloc/p.json", err: "allow_seccomp_profiles"},
		{opt: "seccomp=" + filepath.Join(host, "p.json"), volumes: true, err: "allow_seccomp_profiles"},
		{opt: "seccomp=Builtin", err: "allow_seccomp_profiles"},
		{opt: "seccomp=", err: "allow_seccomp_profiles"},

		{opt: `seccomp={ "a": 1 }`, privileged: true, want: profile},
		{opt: "seccomp=local/p.json", privileged: true, want: profile},
		{opt: "seccomp:local/p.json", privileged: true, want: profile},
		{opt: "seccomp=" + filepath.Join(local, "p.json"), privileged: true, want: profile},
		{opt: "seccomp=../alloc/p.json", privileged: true, want: profile},
		{opt: "seccomp=local/none.json", privileged: true, err: "no such file"},
		{opt: "seccomp=local", privileged: true, err: "directory"},
		{opt: "seccomp=local/fifo", privileged: true, err: "fifo"},
		{opt: "seccomp=local/host.json", privileged: true, volumes: true, err: "local/host.json"},
		{opt: "seccomp=../db/secrets/p.json", privileged: true, volumes: true, err: "allocation"},

		{opt: "seccomp=" + filepath.Join(host, "p.json"), privileged: true, err: "volumes"},
		{opt: "seccomp=" + filepath.Join(host, "none"), privileged: true, err: "volumes"},
		{opt: "seccomp=../../host/p.json", privileged: true, err: "volumes"},
		{opt: "seccomp=" + filepath.Join(host, "p.json"), privileged: true, volumes: true, want: profile},
		{opt: "seccomp=" + filepath.Join(host, "link.json"), privileged: true, volumes: true, want: profile},
		{opt: "seccomp=" + filepath.Join(host, "fifo"), privileged: true, volumes: true, err: "fifo"},
		{opt: "seccomp=/dev/zero", privileged: true, volumes: true, err: "device"},
		{opt: "seccomp=" + filepath.Join(host, "large"), privileged: true, volumes: true, err: "larger"},
		{opt: "seccomp=" + filepath.Join(host, "secret"), privileged: true, volumes: true, err: "JSON"},
	} {
		d := &DriverConfig{AllowPrivileged: c.privileged, Volumes: VolumeConfig{Enabled: c.volumes}}
		in := []string{c.opt}
		done := make(chan struct{})
		var out []string
		var err error
		go func() { defer close(done); out, err = d.securityOpts(runtime.GOOS, task, in) }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: hangs", c.opt)
		}
		if c.err != "" {
			must.ErrorContains(t, err, c.err, must.Sprint(c.opt))
			must.StrNotContains(t, err.Error(), "hunter2")
			must.StrNotContains(t, err.Error(), "'h'")
			continue
		}
		must.NoError(t, err, must.Sprint(c.opt))
		must.Eq(t, []string{c.want}, out)
		must.Eq(t, []string{c.opt}, in)
	}
}

// TestSecurityOpts_AllowSeccompProfiles checks which of the profiles that the operator
// lists a job gets.
func TestSecurityOpts_AllowSeccompProfiles(t *testing.T) {
	testutil.RequireRoot(t)
	ci.Parallel(t)
	top, err := filepath.EvalSymlinks(t.TempDir())
	must.NoError(t, err)
	clientAllocs, host := filepath.Join(top, "allocs"), filepath.Join(top, "host")
	alloc := filepath.Join(clientAllocs, "id")
	for dir, mode := range map[string]os.FileMode{
		filepath.Join(alloc, "web", "local"): 0o755, filepath.Join(clientAllocs, "other"): 0o755,
		host: 0o755, filepath.Join(host, "open"): 0o777, filepath.Join(host, "group"): 0o775,
		filepath.Join(host, "sticky"): 0o777 | os.ModeSticky, filepath.Join(host, "user"): 0o755,
	} {
		must.NoError(t, os.MkdirAll(dir, 0o755))
		must.NoError(t, os.Chmod(dir, mode))
	}
	file := func(mode os.FileMode, elem ...string) string {
		path := filepath.Join(elem...)
		must.NoError(t, os.WriteFile(path, []byte(`{ "a": 1 }`), 0o600))
		must.NoError(t, os.Chmod(path, mode))
		return path
	}
	good := file(0o644, host, "good.json")
	ofUser := file(0o644, host, "of-user.json")
	must.NoError(t, os.Chown(ofUser, 1000, 0))
	inUserDir := file(0o644, host, "user", "p.json")
	must.NoError(t, os.Chown(filepath.Join(host, "user"), 1000, 0))
	link := filepath.Join(host, "link.json")
	must.NoError(t, os.Symlink("good.json", link))
	linkDir := filepath.Join(top, "link")
	must.NoError(t, os.Symlink("host", linkDir))
	fifo := filepath.Join(host, "fifo")
	must.NoError(t, unix.Mkfifo(fifo, 0o600))
	inAlloc := file(0o644, alloc, "web", "local", "p.json")
	task := &drivers.TaskConfig{Name: "web", AllocDir: alloc}

	for _, c := range []struct {
		name  string
		allow string
		opt   string // the path in the job, allow when empty
		err   string
	}{
		{name: "listed", allow: good},
		{name: "not clean", allow: good, opt: host + "/./user/../good.json"},
		{name: "in a sticky directory", allow: file(0o644, host, "sticky", "p.json")},
		{name: "another one", allow: good, opt: ofUser, err: "allow_seccomp_profiles"},
		{name: "listed directory", allow: host, opt: good, err: "allow_seccomp_profiles"},
		{name: "relative", allow: good, opt: "../../../host/good.json", err: "allow_seccomp_profiles"},
		{name: "link to a listed one", allow: good, opt: link, err: "allow_seccomp_profiles"},
		{name: "inline", allow: good, opt: `{"a":1}`, err: "allow_seccomp_profiles"},

		{name: "missing", allow: filepath.Join(host, "none.json"), err: "no such file"},
		{name: "directory", allow: host, err: "directory"},
		{name: "fifo", allow: fifo, err: "fifo"},
		{name: "link", allow: link, err: "is a link"},
		{name: "below a link", allow: filepath.Join(linkDir, "good.json"), err: "is a link"},
		{name: "of another user", allow: ofUser, err: "not of root"},
		{name: "in a directory of another user", allow: inUserDir, err: "not of root"},
		{name: "written by all", allow: file(0o666, host, "w.json"), err: "can write"},
		{name: "written by all in a sticky directory", allow: file(0o666, host, "sticky", "w.json"), err: "can write"},
		{name: "written by a group", allow: file(0o664, host, "g.json"), err: "can write"},
		{name: "in a directory for all", allow: file(0o644, host, "open", "p.json"), err: "can write"},
		{name: "in a directory for a group", allow: file(0o644, host, "group", "p.json"), err: "can write"},
		{name: "in the task", allow: inAlloc, err: "allocation"},
		{name: "in another allocation", allow: file(0o644, clientAllocs, "other", "p.json"), err: "allocation"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.opt == "" {
				c.opt = c.allow
			}
			d := &DriverConfig{AllowSeccompProfiles: []string{c.allow}}
			out, err := d.securityOpts(runtime.GOOS, task, []string{"seccomp=" + c.opt})
			if c.err != "" {
				must.ErrorContains(t, err, c.err)
				return
			}
			must.NoError(t, err)
			must.Eq(t, []string{`seccomp={"a":1}`}, out)
		})
	}
}

// TestDriver_StartTask_SeccompProfile checks that a task with a profile of its own fails
// for good.
func TestDriver_StartTask_SeccompProfile(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)

	task, cfg, _ := dockerTask(t)
	cfg.SecurityOpt = []string{`seccomp={"defaultAction":"SCMP_ACT_ERRNO"}`}
	must.NoError(t, task.EncodeConcreteDriverConfig(cfg))
	d := dockerDriverHarness(t, nil)
	defer d.MkAllocDir(task, true)()
	copyImage(t, task.TaskDir(), "busybox.tar")

	_, _, err := d.StartTask(task)
	must.ErrorContains(t, err, "allow_seccomp_profiles")
	must.False(t, structs.IsRecoverable(err))
}

// TestDriver_StartTask_AllowSeccompProfiles runs a task with a profile of the operator.
func TestDriver_StartTask_AllowSeccompProfiles(t *testing.T) {
	testutil.RequireRoot(t)
	ci.Parallel(t)
	testutil.DockerCompatible(t)

	content, err := os.ReadFile("./test-resources/docker/seccomp.json")
	must.NoError(t, err)
	profile := filepath.Join(t.TempDir(), "web.json")
	must.NoError(t, os.WriteFile(profile, content, 0o600))

	task, cfg, _ := dockerTask(t)
	cfg.SecurityOpt = []string{"seccomp=" + profile}
	must.NoError(t, task.EncodeConcreteDriverConfig(cfg))
	client, _, handle, cleanup := dockerSetup(t, task, map[string]any{"allow_seccomp_profiles": []string{profile}})
	defer cleanup()

	container, err := client.InspectContainer(handle.containerID)
	must.NoError(t, err)
	must.StrContains(t, container.HostConfig.SecurityOpt[0], "SCMP_ACT_ERRNO")
}

func TestConfig_AllowSeccompProfiles(t *testing.T) {
	ci.Parallel(t)
	for value, valid := range map[string]bool{
		"/etc/norca/seccomp/web.json": true,
		"":                            false,
		"web.json":                    false,
		"etc/web.json":                false,
		"/etc/norca/../web.json":      false,
		"/etc/norca/seccomp/":         false,
		"/etc/norca/seccomp/*.json":   false,
		`{"a":1}`:                     false,
	} {
		config := DriverConfig{AllowSeccompProfiles: []string{value}}
		var data []byte
		must.NoError(t, base.MsgPackEncode(&data, &config))
		ctx, cancel := context.WithCancel(context.Background())
		err := NewDockerDriver(ctx, testlog.HCLogger(t)).(*Driver).SetConfig(&base.Config{PluginConfig: data})
		cancel()
		if valid {
			must.NoError(t, err, must.Sprint(value))
		} else {
			must.ErrorContains(t, err, "allow_seccomp_profiles", must.Sprint(value))
		}
	}
}
