// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package executor

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/opencontainers/runc/libcontainer"
	lutils "github.com/opencontainers/runc/libcontainer/utils"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

func TestSetProcessUser(t *testing.T) {
	ci.Parallel(t)

	rootfs := t.TempDir()
	must.NoError(t, os.MkdirAll(filepath.Join(rootfs, "etc"), 0o755))
	must.NoError(t, os.WriteFile(filepath.Join(rootfs, "etc", "passwd"), []byte(
		"root:x:0:0:root:/root:/bin/sh\n"+
			"nobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n"+
			"alice:x:1001:1001:alice:/home/alice:/bin/sh\n"), 0o644))
	must.NoError(t, os.WriteFile(filepath.Join(rootfs, "etc", "group"), []byte(
		"root:x:0:\n"+
			"nogroup:x:65534:\n"+
			"alice:x:1001:\n"+
			"video:x:44:alice\n"+
			"audio:x:29:alice,bob\n"), 0o644))

	cases := []struct {
		name  string
		spec  string
		uid   int
		gid   int
		sgids []int
	}{
		{name: "default root", spec: "", uid: 0, gid: 0},
		{name: "by name", spec: "nobody", uid: 65534, gid: 65534},
		{name: "supplementary groups", spec: "alice", uid: 1001, gid: 1001, sgids: []int{44, 29}},
		{name: "numeric without entry", spec: "2000:3000", uid: 2000, gid: 3000},
		{name: "name and group", spec: "alice:video", uid: 1001, gid: 44},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &libcontainer.Process{}
			must.NoError(t, setProcessUser(p, &ExecCommand{TaskDir: rootfs}, tc.spec))
			must.Eq(t, tc.uid, p.UID)
			must.Eq(t, tc.gid, p.GID)
			must.SliceContainsAll(t, tc.sgids, p.AdditionalGroups)
		})
	}

	t.Run("unknown user", func(t *testing.T) {
		p := &libcontainer.Process{}
		must.Error(t, setProcessUser(p, &ExecCommand{TaskDir: rootfs}, "mallory"))
	})

	// The file can be of the job.
	t.Run("another name of root", func(t *testing.T) {
		passwd := filepath.Join(rootfs, "etc", "passwd")
		must.NoError(t, os.WriteFile(passwd, []byte("root:x:0:0::/:\nnobody:x:0:65534::/:\n"), 0o644))
		for _, spec := range []string{"nobody", "nobody:nogroup"} {
			must.ErrorContains(t, setProcessUser(&libcontainer.Process{}, &ExecCommand{TaskDir: rootfs}, spec), "ID of root")
		}
		for _, spec := range []string{"root", "0", "0:0", "root:nogroup"} {
			must.NoError(t, setProcessUser(&libcontainer.Process{}, &ExecCommand{TaskDir: rootfs}, spec))
		}
	})

	t.Run("another name of the group root", func(t *testing.T) {
		rootfs := t.TempDir()
		must.NoError(t, os.MkdirAll(filepath.Join(rootfs, "etc"), 0o755))
		must.NoError(t, os.WriteFile(filepath.Join(rootfs, "etc", "passwd"),
			[]byte("root:x:0:0::/:\nnobody:x:65534:65534::/:\n"), 0o644))
		must.NoError(t, os.WriteFile(filepath.Join(rootfs, "etc", "group"),
			[]byte("root:x:0:\nof-the-job:x:0:\nnogroup:x:65534:\n"), 0o644))
		for _, spec := range []string{"nobody:of-the-job", "1000:of-the-job", "nobody:of-the-job:x"} {
			must.ErrorContains(t, setProcessUser(&libcontainer.Process{}, &ExecCommand{TaskDir: rootfs}, spec), "ID of root")
		}
		// The client has refused these already, unless it allows root.
		for _, spec := range []string{"nobody:root", "nobody:0", "root:of-the-job", "nobody:nogroup", "nobody"} {
			must.NoError(t, setProcessUser(&libcontainer.Process{}, &ExecCommand{TaskDir: rootfs}, spec), must.Sprint(spec))
		}
	})
}

// The files can be of the job. They give no user the group root that does not have it on the
// node. The tests run where nobody has the ID and the group 65534.
func TestSetProcessUser_RootGroup(t *testing.T) {
	ci.Parallel(t)
	const passwd, group = "root:x:0:0::/:\nnobody:x:65534:65534::/:\n", "root:x:0:\nnogroup:x:65534:\n"
	for _, tc := range []struct {
		name, passwd, group string
		refused, allowed    []string
	}{
		{"by the main group", "nobody:x:65534:0::/:\nweb:x:123456:0::/:\n", group,
			[]string{"nobody", "65534", "web", "123456", "nobody:"}, []string{"nobody:nogroup", "123456:123456"}},
		{"by another group", passwd + "web:x:123456:123456::/:\n", "root:x:0:nobody,web\nnogroup:x:65534:\n",
			[]string{"nobody", "65534", "web", "123456"}, []string{"nobody:nogroup"}},
		{"without an entry for the user", "root:x:0:0::/:\n", group, []string{"65534"}, []string{"65534:65534", "65534:nogroup"}},
		// The client has refused these already, unless it allows root.
		{"with root allowed", passwd, group, nil, []string{"nobody:0", "123456", "123456:0", "root", "0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rootfs := t.TempDir()
			must.NoError(t, os.MkdirAll(filepath.Join(rootfs, "etc"), 0o755))
			must.NoError(t, os.WriteFile(filepath.Join(rootfs, "etc", "passwd"), []byte(tc.passwd), 0o644))
			must.NoError(t, os.WriteFile(filepath.Join(rootfs, "etc", "group"), []byte(tc.group), 0o644))
			for _, spec := range tc.refused {
				err := setProcessUser(&libcontainer.Process{}, &ExecCommand{TaskDir: rootfs}, spec)
				must.ErrorContains(t, err, "group of root", must.Sprint(spec))
			}
			for _, spec := range tc.allowed {
				must.NoError(t, setProcessUser(&libcontainer.Process{}, &ExecCommand{TaskDir: rootfs}, spec), must.Sprint(spec))
			}
		})
	}
}

func TestSetProcessUser_SymlinkStaysInRootfs(t *testing.T) {
	ci.Parallel(t)

	// a passwd file outside of the rootfs that must never be read
	outside := t.TempDir()
	must.NoError(t, os.WriteFile(filepath.Join(outside, "passwd"), []byte(
		"evil:x:4242:4242::/:/bin/sh\n"), 0o644))

	rootfs := t.TempDir()
	must.NoError(t, os.MkdirAll(filepath.Join(rootfs, "etc"), 0o755))
	must.NoError(t, os.Symlink(filepath.Join(outside, "passwd"), filepath.Join(rootfs, "etc", "passwd")))

	p := &libcontainer.Process{}
	must.Error(t, setProcessUser(p, &ExecCommand{TaskDir: rootfs}, "evil"))
}

func TestRecvFile(t *testing.T) {
	ci.Parallel(t)

	parent, child, err := lutils.NewSockPair("test")
	must.NoError(t, err)
	defer parent.Close()
	defer child.Close()

	f, err := os.CreateTemp(t.TempDir(), "recv")
	must.NoError(t, err)
	defer f.Close()
	_, err = f.WriteString("hello")
	must.NoError(t, err)

	// send the file the way the container init sends the console
	err = unix.Sendmsg(int(child.Fd()), []byte(f.Name()), unix.UnixRights(int(f.Fd())), nil, 0)
	must.NoError(t, err)

	got, err := recvFile(parent)
	must.NoError(t, err)
	defer got.Close()
	must.Eq(t, f.Name(), got.Name())

	buf := make([]byte, 5)
	_, err = got.ReadAt(buf, 0)
	must.NoError(t, err)
	must.Eq(t, "hello", string(buf))
}

// TestSetProcessUser_Env asserts that a task run as a user gets the USER,
// LOGNAME and HOME of that user, not those of the agent.
func TestSetProcessUser_Env(t *testing.T) {
	ci.Parallel(t)

	rootfs := t.TempDir()
	must.NoError(t, os.MkdirAll(filepath.Join(rootfs, "etc"), 0o755))
	must.NoError(t, os.WriteFile(filepath.Join(rootfs, "etc", "passwd"), []byte(
		"root:x:0:0:root:/root:/bin/sh\n"+
			"alice:x:1001:1001:alice:/home/alice:/bin/sh\n"), 0o644))
	must.NoError(t, os.WriteFile(filepath.Join(rootfs, "etc", "group"), []byte("alice:x:1001:\n"), 0o644))

	agentEnv := []string{"PATH=/usr/bin", "USER=root", "LOGNAME=root", "HOME=/root"}
	for _, spec := range []string{"alice", "1001"} {
		t.Run(spec, func(t *testing.T) {
			p := &libcontainer.Process{Env: slices.Clone(agentEnv)}
			must.NoError(t, setProcessUser(p, &ExecCommand{TaskDir: rootfs}, spec))
			must.SliceContainsAll(t, []string{"PATH=/usr/bin", "USER=alice", "LOGNAME=alice", "HOME=/home/alice"}, p.Env)
		})
	}

	t.Run("no user", func(t *testing.T) {
		p := &libcontainer.Process{Env: slices.Clone(agentEnv)}
		must.NoError(t, setProcessUser(p, &ExecCommand{TaskDir: rootfs}, ""))
		must.Eq(t, agentEnv, p.Env)
	})
}
