// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux && vmhost

// Package hosttest has the tests of the VM driver on a host with KVM, QEMU and libvirt. See
// README.md for what they need.
package hosttest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/uuid"
)

// guestTime is long, because a guest boots very slowly on a host that is a VM itself.
const guestTime = 8 * time.Minute

const (
	// All that the tests make has a name with this, or one that begins with the ID of an
	// allocation of the test. Only that goes away again.
	hostPrefix = "norca-t19-"

	imageVariable      = "NORCA_VM_TEST_IMAGE"       // cirros
	logsVariable       = "NORCA_VM_TEST_LOGS"        // a directory that keeps the logs of the agent and the driver
	agentImageVariable = "NORCA_VM_TEST_AGENT_IMAGE" // a cloud image with cloud-init and a guest agent
)

// needs returns the value of a variable, or skips the test.
func needs(t testing.TB, variable string) string {
	value := os.Getenv(variable)
	if value == "" {
		t.Skipf("%s is not set, see README.md", variable)
	}
	return value
}

// command runs a program that has to work, and returns its output.
func command(t testing.TB, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	must.NoError(t, err, must.Sprintf("%s %q: %s", name, args, out))
	return string(out)
}

// await repeats what needs time on a host.
func await(t testing.TB, what string, limit time.Duration, f func() (ok bool, seen any)) {
	t.Helper()
	for end := time.Now().Add(limit); ; time.Sleep(200 * time.Millisecond) {
		ok, seen := f()
		if ok {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("not in %v: %s. Seen last: %v", limit, what, seen)
		}
	}
}

// newDir makes a directory that the user of QEMU can pass.
func newDir(t testing.TB) string {
	dir := "/var/lib/" + hostPrefix + uuid.Short()
	must.NoError(t, os.Mkdir(dir, 0o711))
	t.Cleanup(func() { must.NoError(t, os.RemoveAll(dir)) })
	return dir
}

// qemus returns the number of each QEMU of Norca on this host by the ID of its VM. A process
// that has ended but was not waited for is none.
func qemus() map[string][]int {
	found := map[string][]int{}
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		line, _ := os.ReadFile("/proc/" + e.Name() + "/cmdline")
		stat, _ := os.ReadFile("/proc/" + e.Name() + "/stat")
		_, name, isVM := bytes.Cut(line, []byte("\x00guest=norca-"))
		if !isVM || bytes.Contains(stat, []byte(") Z ")) {
			continue
		}
		name, _, _ = bytes.Cut(name, []byte(","))
		id := "norca-" + string(name)
		found[id] = append(found[id], pid)
	}
	return found
}

// qemuOf returns the one QEMU of an allocation, or 0. Two are always wrong.
func qemuOf(t testing.TB, allocID string) int {
	t.Helper()
	var pids []int
	for id, of := range qemus() {
		if strings.HasPrefix(id, "norca-"+allocID+"-") {
			pids = append(pids, of...)
		}
	}
	must.LessEq(t, 1, len(pids), must.Sprintf("QEMU processes of one allocation: %v", pids))
	if len(pids) == 0 {
		return 0
	}
	return pids[0]
}

// look returns all that a VM can leave on this host.
func look(t testing.TB) []string {
	t.Helper()
	var seen []string
	add := func(kind string, names ...string) {
		for _, name := range names {
			if name = strings.TrimSpace(name); name != "" {
				seen = append(seen, kind+" "+name)
			}
		}
	}
	add("domain", strings.Split(command(t, "virsh", "-q", "list", "--all", "--name"), "\n")...)
	for id := range qemus() {
		add("process", id)
	}
	for _, line := range strings.Split(command(t, "ip", "-o", "link"), "\n") {
		if fields := strings.Fields(line); len(fields) > 1 {
			name, _, _ := strings.Cut(strings.TrimSuffix(fields[1], ":"), "@")
			add("link", name)
		}
	}
	rules, err := nftables.New()
	must.NoError(t, err)
	tables, err := rules.ListTables()
	must.NoError(t, err)
	for _, table := range tables {
		add("rules", fmt.Sprintf("table %d %s", table.Family, table.Name))
	}
	for _, dir := range []string{"/run/netns", "/etc/apparmor.d/libvirt", "/var/log/libvirt/qemu", "/run/libvirt/qemu",
		"/var/lib/libvirt/qemu", "/run/norca/vm", "/run/norca/vm/qemu", "/run/norca/vm/network"} {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			// The daemon has files of its own there, which come and go with it.
			if !strings.HasSuffix(dir, "lib/libvirt/qemu") && dir != "/run/libvirt/qemu" || strings.Contains(e.Name(), "norca-") {
				add("file", filepath.Join(dir, e.Name()))
			}
		}
	}
	slices.Sort(seen)
	return seen
}

// mustLeaveNothing compares the host at the end of the test with now. What is there for good
// after the first use is no rest: allowed has a part of such a name.
func mustLeaveNothing(t testing.TB, allowed ...string) {
	before := look(t)
	t.Cleanup(func() {
		var left []string
		for end := time.Now().Add(40 * time.Second); ; time.Sleep(time.Second) {
			left = left[:0]
			for _, name := range look(t) {
				isAllowed := slices.ContainsFunc(allowed, func(part string) bool { return strings.Contains(name, part) })
				if !isAllowed && !slices.Contains(before, name) {
					left = append(left, name)
				}
			}
			if len(left) == 0 || time.Now().After(end) {
				break
			}
		}
		must.SliceEmpty(t, left, must.Sprintf("this is left on the host: %q", left))
	})
}

// images is a web server with images, and with a certificate that only the tests know.
type images struct {
	url     string
	ca      string // the file with the certificate, for SSL_CERT_FILE
	digests map[string]string

	mu    sync.Mutex
	files map[string]string
	loads map[string]int // how often each file was asked for
}

func newImages(t testing.TB, dir string, files map[string]string) *images {
	s := &images{files: files, digests: map[string]string{}, loads: map[string]int{}, ca: filepath.Join(dir, "ca.pem")}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		s.mu.Lock()
		s.loads[name]++
		file := s.files[name]
		s.mu.Unlock()
		if file == "" {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, file)
	}))
	t.Cleanup(server.Close)
	s.url = server.URL
	must.NoError(t, os.WriteFile(s.ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o644))
	for name, path := range files {
		f, err := os.Open(path)
		must.NoError(t, err)
		sum := sha256.New()
		_, err = io.Copy(sum, f)
		must.NoError(t, errors.Join(err, f.Close()))
		s.digests[name] = "sha256:" + hex.EncodeToString(sum.Sum(nil))
	}
	return s
}

func (s *images) loaded(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loads[name]
}

// stopLibvirt stops the daemon with its sockets, which would start it again. Only what was
// on comes back.
func stopLibvirt(t testing.TB) (start func()) {
	t.Helper()
	var on []string
	for _, suffix := range []string{".socket", "-ro.socket", "-admin.socket", ".service"} {
		if unit := daemonName() + suffix; exec.Command("systemctl", "-q", "is-active", unit).Run() == nil {
			on = append(on, unit)
		}
	}
	must.SliceNotEmpty(t, on)
	start = func() { command(t, "systemctl", append([]string{"start"}, on...)...) }
	t.Cleanup(start)
	command(t, "systemctl", append([]string{"stop"}, on...)...)
	return start
}

// daemonName is that of the daemon for QEMU, which some systems have split off.
func daemonName() string {
	if exec.Command("systemctl", "-q", "is-enabled", "virtqemud.socket").Run() == nil {
		return "virtqemud"
	}
	return "libvirtd"
}
