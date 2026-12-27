// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package docker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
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
		{opt: "apparmor=docker-default", want: "apparmor=docker-default"},
		{opt: "label=type:container_t", want: "label=type:container_t"},
		{opt: "x", err: "invalid security_opt"},
		{opt: "seccomp", err: "invalid security_opt"},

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

		{opt: `seccomp={ "a": 1 }`, want: profile},
		{opt: "seccomp=local/p.json", want: profile},
		{opt: "seccomp:local/p.json", want: profile},
		{opt: "seccomp=" + filepath.Join(local, "p.json"), want: profile},
		{opt: "seccomp=../alloc/p.json", want: profile},
		{opt: "seccomp=local/none.json", err: "no such file"},
		{opt: "seccomp=local", err: "directory"},
		{opt: "seccomp=local/fifo", err: "fifo"},
		{opt: "seccomp=local/host.json", volumes: true, err: "local/host.json"},
		{opt: "seccomp=../db/secrets/p.json", volumes: true, err: "allocation"},

		{opt: "seccomp=" + filepath.Join(host, "p.json"), err: "volumes"},
		{opt: "seccomp=" + filepath.Join(host, "none"), err: "volumes"},
		{opt: "seccomp=" + filepath.Join(host, "p.json"), privileged: true, err: "volumes"},
		{opt: "seccomp=../../host/p.json", err: "volumes"},
		{opt: "seccomp=" + filepath.Join(host, "p.json"), volumes: true, want: profile},
		{opt: "seccomp=" + filepath.Join(host, "link.json"), volumes: true, want: profile},
		{opt: "seccomp=" + filepath.Join(host, "fifo"), volumes: true, err: "fifo"},
		{opt: "seccomp=/dev/zero", volumes: true, err: "device"},
		{opt: "seccomp=" + filepath.Join(host, "large"), volumes: true, err: "larger"},
		{opt: "seccomp=" + filepath.Join(host, "secret"), volumes: true, err: "JSON"},
	} {
		d := &DriverConfig{AllowPrivileged: c.privileged, Volumes: VolumeConfig{Enabled: c.volumes}}
		in := []string{c.opt}
		done := make(chan struct{})
		var out []string
		var err error
		go func() { defer close(done); out, err = d.securityOpts(task, in) }()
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
