// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux && vmhost

package qemu

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt/virttest"
)

// These tests start VMs. They need root, KVM and libvirt, and they stop its
// daemon and start it again. hostImageVariable names an image of cirros.
//
// All that they make has a name with hostTestPrefix, and only what they made
// goes away again.
const (
	hostTestPrefix = "norca-t13-"

	// An image with UEFI and an agent in the guest, as the cloud image of Rocky.
	hostAgentImageVariable = "NORCA_VM_TEST_AGENT_IMAGE"
	// A tap device that is there already, for the first VM of each test. Without it
	// the VMs have no card.
	hostTapVariable = "NORCA_VM_TEST_TAP"
	// A directory with less space than the guest writes, and more than enoughSpace
	// after the file "filler" in it is gone.
	hostSmallVariable = "NORCA_VM_TEST_SMALL_DIR"
	// "yes" allows a test to change the configuration of libvirt and to put it back.
	hostConfigVariable = "NORCA_VM_TEST_CHANGE_CONFIG"
)

type realHost struct {
	t      testing.TB
	h      *Hypervisor
	dir    string // for the disks, passable for QEMU
	runDir string
	base   string
	vms    []virt.VMID
	left   []string // directories of libvirt that outlive a restart of the host
}

func newRealHost(t testing.TB) *realHost {
	image := os.Getenv(hostImageVariable)
	if image == "" {
		t.Skipf("%s names no image", hostImageVariable)
	}
	var random [4]byte
	rand.Read(random[:])
	name := hostTestPrefix + hex.EncodeToString(random[:])
	r := &realHost{t: t, dir: "/var/lib/libvirt/images/" + name, runDir: "/run/" + name}
	for _, dir := range []string{r.dir, r.runDir} {
		// It is an error if there is one already.
		must.NoError(t, os.Mkdir(dir, 0o711))
		t.Cleanup(func() { must.NoError(t, os.RemoveAll(dir)) })
	}
	t.Cleanup(func() {
		for _, dir := range r.left {
			must.NoError(t, os.RemoveAll(dir))
		}
	})
	h, err := New(Config{NodeID: name, RunDir: r.runDir + "/vm"}, hclog.New(&hclog.LoggerOptions{Output: t.Output(), Level: hclog.Debug}))
	must.NoError(t, err)
	h.partition = "/norcat13"
	r.h = h
	t.Cleanup(h.Close)
	r.base = r.image(image, "base.qcow2")
	return r
}

// image puts a copy into the directory of the test, as the store has its images.
func (r *realHost) image(from, name string) string {
	path := filepath.Join(r.dir, name)
	out, err := exec.Command("cp", from, path).CombinedOutput()
	must.NoError(r.t, err, must.Sprint(string(out)))
	group, err := r.h.Group(r.t.Context())
	must.NoError(r.t, err)
	must.NoError(r.t, os.Chown(path, 0, group))
	must.NoError(r.t, os.Chmod(path, 0o640))
	return path
}

func (r *realHost) spec(t testing.TB, dir, base string) *virt.Spec {
	id := virt.VMID(fmt.Sprintf("%s-%d", filepath.Base(r.dir), len(r.vms)))
	r.vms = append(r.vms, id)
	disk := filepath.Join(dir, string(id)+".qcow2")
	out, err := exec.Command("qemu-img", "create", "-q", "-f", "qcow2", "-b", base, "-F", "qcow2", disk, "12G").CombinedOutput()
	must.NoError(t, err, must.Sprint(string(out)))
	t.Cleanup(func() { os.Remove(disk) })
	s := &virt.Spec{
		ID:    id,
		Owner: virt.Owner{NodeID: r.h.nodeID, Namespace: "default", JobID: "</name>job", AllocID: "a", Task: "web", Start: "s"},
		VCPUs: 1, CPU: virt.CPU{Weight: 100}, MemoryBytes: 192 << 20, LimitBytes: 600 << 20,
		Firmware: virt.FirmwareBIOS,
		Disks:    []virt.Disk{{Name: "root", Path: disk, Format: formatQcow2, Base: base}},
	}
	if tap := os.Getenv(hostTapVariable); tap != "" && len(r.vms) == 1 {
		s.Cards = []virt.Card{{Name: "default", Device: tap, MAC: "52:54:00:13:13:13", MTU: 1400}}
	}
	return s
}

func hostQEMU(id virt.VMID) int {
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		line, _ := os.ReadFile("/proc/" + e.Name() + "/cmdline")
		stat, _ := os.ReadFile("/proc/" + e.Name() + "/stat")
		if bytes.Contains(line, []byte("\x00guest="+string(id)+",")) && !bytes.Contains(stat, []byte(") Z ")) {
			return pid
		}
	}
	return 0
}

func systemctl(t testing.TB, args ...string) string {
	out, err := exec.Command("systemctl", args...).Output()
	if err != nil && args[0] != "is-active" {
		t.Fatalf("systemctl %q: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// daemonUnits returns the sockets of the daemon that are on now, and its service.
func daemonUnits(t testing.TB) (sockets []string, service string) {
	name := "libvirtd"
	if systemctl(t, "is-active", "virtqemud.socket") == "active" {
		name = "virtqemud"
	}
	for _, suffix := range []string{".socket", "-ro.socket", "-admin.socket"} {
		if systemctl(t, "is-active", name+suffix) == "active" {
			sockets = append(sockets, name+suffix)
		}
	}
	return sockets, name + ".service"
}

func (r *realHost) lose(t testing.TB) (back func()) {
	sockets, service := daemonUnits(t)
	back = sync.OnceFunc(func() { systemctl(t, append([]string{"start"}, append(sockets, service)...)...) })
	t.Cleanup(back)
	systemctl(t, append([]string{"stop"}, append(sockets, service)...)...)
	return back
}

func (r *realHost) hang(t testing.TB) (release func()) {
	_, service := daemonUnits(t)
	pid, err := strconv.Atoi(systemctl(t, "show", "-p", "MainPID", "--value", service))
	must.NoError(t, err)
	must.Positive(t, pid)
	release = sync.OnceFunc(func() { must.NoError(t, unix.Kill(pid, unix.SIGCONT)) })
	t.Cleanup(release)
	must.NoError(t, unix.Kill(pid, unix.SIGSTOP))
	return release
}

// reboot is a restart of the host as the VMs of this test see it.
func (r *realHost) reboot(t testing.TB) {
	back := r.lose(t)
	for _, id := range r.vms {
		if pid := hostQEMU(id); pid > 0 {
			must.NoError(t, unix.Kill(pid, unix.SIGKILL))
		}
	}
	for _, id := range r.vms {
		must.NoError(t, r.h.sys.waitGone(t.Context(), id, nil))
	}
	// All of /run is new after a restart. With these files left, the daemon would take
	// the VMs over, and that is not what it does then.
	for _, id := range r.vms {
		for _, suffix := range []string{".xml", ".pid"} {
			must.NoError(t, removeFile(qemuDir+string(id)+suffix))
		}
	}
	r.labelsOfEarlierBoot(t)
	must.NoError(t, os.RemoveAll(r.h.proofs.dir))
	r.h.boot = func() (string, error) { return "another-boot", nil }
	back()
}

// labelsOfEarlierBoot: libvirt notes at each file of a VM what label it had before, and
// the time when the host started. A note with another time counts no more.
func (r *realHost) labelsOfEarlierBoot(t testing.TB) {
	const stateDir = "/var/lib/libvirt/qemu"
	for _, parent := range []string{stateDir, stateDir + "/channel/target"} {
		entries, err := os.ReadDir(parent)
		if !errors.Is(err, fs.ErrNotExist) { // the second is not in each version
			must.NoError(t, err)
		}
		for _, e := range entries {
			for _, id := range r.vms {
				if strings.HasPrefix(e.Name(), "domain-") && strings.HasSuffix(e.Name(), "-"+string(id)) {
					r.left = append(r.left, filepath.Join(parent, e.Name()))
				}
			}
		}
	}
	for _, dir := range append([]string{r.dir}, r.left...) {
		must.NoError(t, filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
			for _, model := range []string{"dac", "selinux"} {
				note := "trusted.libvirt.security.timestamp_" + model
				if size, no := unix.Lgetxattr(path, note, nil); no == nil && size > 0 {
					err = errors.Join(err, unix.Lsetxattr(path, note, []byte("1"), unix.XATTR_REPLACE))
				}
			}
			return err
		}))
	}
}

func TestContract_Host(t *testing.T) {
	virttest.RunHypervisorTests(t, func(t testing.TB) *virttest.Host {
		r := newRealHost(t)
		host := &virttest.Host{
			Hypervisor: r.h,
			NewSpec:    func(t testing.TB) *virt.Spec { return r.spec(t, r.dir, r.base) },
			NewBrokenSpec: func(t testing.TB) *virt.Spec {
				s := r.spec(t, r.dir, r.base)
				must.NoError(t, os.Remove(s.Disks[0].Path))
				return s
			},
			Timeout: 150 * time.Second,
			Alive:   func(_ testing.TB, id virt.VMID) bool { return hostQEMU(id) > 0 },
			Hang:    r.hang, Lose: r.lose, Reboot: r.reboot,
			Skip: map[string]string{},
		}
		if image := os.Getenv(hostAgentImageVariable); image == "" {
			host.Skip["guest_agent_shuts_down"] = hostAgentImageVariable + " names no image"
		} else {
			host.NewAgentSpec = func(t testing.TB) *virt.Spec {
				s := r.spec(t, r.dir, r.image(image, "agent.qcow2"))
				s.GuestAgent = true
				s.Firmware = virt.FirmwareUEFI
				s.MemoryBytes, s.LimitBytes = 1200<<20, 1700<<20
				return s
			}
		}
		return host
	})
}

// start starts a VM that is gone at the end of the test.
func (r *realHost) start(dir string) *virt.Spec {
	r.t.Helper()
	return r.startWith(dir, func(*virt.Spec) {})
}

func (r *realHost) startWith(dir string, change func(*virt.Spec)) *virt.Spec {
	r.t.Helper()
	s := r.spec(r.t, dir, r.base)
	s.CPU.Weight = virt.CPUWeightMin
	change(s)
	r.t.Cleanup(func() {
		ctx := context.Background()
		r.again("the VM is removed", func() error {
			return errors.Join(r.h.PowerOff(ctx, s.ID), r.h.Remove(ctx, s.ID))
		})
	})
	must.NoError(r.t, r.h.Define(r.t.Context(), s))
	must.NoError(r.t, r.h.Start(r.t.Context(), s.ID))
	return s
}

// again repeats what can fail while the daemon starts.
func (r *realHost) again(what string, f func() error) {
	r.t.Helper()
	for end := time.Now().Add(150 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		err := f()
		if err == nil {
			return
		}
		if time.Now().After(end) {
			r.t.Errorf("it does not come: %s: %v", what, err)
			return
		}
	}
}

func (r *realHost) await(id virt.VMID, ok func(virt.State) bool) virt.State {
	r.t.Helper()
	for end := time.Now().Add(150 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		state, err := r.h.State(r.t.Context(), id)
		if err == nil && ok(state) {
			return state
		}
		if time.Now().After(end) {
			r.t.Fatalf("the VM is still %v, error %v", state, err)
		}
	}
}

func isEnded(s virt.State) bool { return s.Phase == virt.PhaseEnded }

// TestConsoleSocket: the console works in both directions, and nobody but root
// reaches it.
func TestConsoleSocket(t *testing.T) {
	r := newRealHost(t)
	s := r.start(r.dir)
	socket := r.h.proofs.console(s.ID)
	info, err := os.Stat(filepath.Dir(socket))
	must.NoError(t, err)
	must.Eq(t, 0o700, info.Mode().Perm())
	must.Eq(t, 0, info.Sys().(*syscall.Stat_t).Uid)

	// The thread ends with the function, and its rights with it.
	refused := make(chan error)
	go func() {
		runtime.LockOSThread()
		unix.SetfsgidRetGid(65534)
		unix.SetfsuidRetUid(65534)
		fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
		if err == nil {
			err = unix.Connect(fd, &unix.SockaddrUnix{Name: socket})
			unix.Close(fd)
		}
		refused <- err
	}()
	must.ErrorIs(t, <-refused, unix.EACCES)

	c := r.console(s.ID)
	c.until("cirros login:")
	c.say("cirros")
	c.until("Password:")
}

type hostConsole struct {
	t    testing.TB
	c    io.ReadWriteCloser
	seen string // since the last text that until found
}

func (r *realHost) console(id virt.VMID) *hostConsole {
	c, err := r.h.OpenConsole(r.t.Context(), id)
	must.NoError(r.t, err)
	r.t.Cleanup(func() { c.Close() })
	must.NoError(r.t, c.(net.Conn).SetDeadline(time.Now().Add(200*time.Second)))
	return &hostConsole{t: r.t, c: c}
}

func (c *hostConsole) until(text string) {
	c.t.Helper()
	for buf := make([]byte, 4096); !strings.Contains(c.seen, text); {
		n, err := c.c.Read(buf)
		must.NoError(c.t, err, must.Sprintf("%q did not come", text))
		c.seen += string(buf[:n])
	}
	_, c.seen, _ = strings.Cut(c.seen, text)
}

func (c *hostConsole) say(line string) {
	c.t.Helper()
	_, err := io.WriteString(c.c, line+"\n")
	must.NoError(c.t, err)
}

// login is for each image of cirros.
func (c *hostConsole) login() {
	c.t.Helper()
	c.until("cirros login:")
	time.Sleep(time.Second) // it drops what comes too early
	c.say("cirros")
	c.until("Password:")
	c.say("gocubsgo")
	c.until("$ ")
}

// TestRealHost_ShutdownUnseen: the daemon that ended the QEMU of a guest that shut down
// is gone before the agent asks. A daemon without work goes by itself. A host with
// SELinux needs its audit for a daemon that the agent never saw.
func TestRealHost_ShutdownUnseen(t *testing.T) {
	r := newRealHost(t)
	r.shutdownUnseen(func(*proof) {})
	r.shutdownUnseen(func(p *proof) { p.Daemon = 0 })
}

func (r *realHost) shutdownUnseen(change func(*proof)) {
	t := r.t
	t.Helper()
	s := r.start(r.dir)
	c := r.console(s.ID)
	c.login()
	c.say("sudo poweroff")
	c.until("Power down")
	must.NoError(t, r.h.sys.waitGone(t.Context(), s.ID, nil))
	for end := time.Now().Add(20 * time.Second); r.h.sys.lastEnd(s.ID, nil).said == 0; time.Sleep(20 * time.Millisecond) {
		must.True(t, time.Now().Before(end), must.Sprint("libvirt writes the end down"))
	}
	before := r.h.sys.daemon()
	must.Positive(t, before)
	must.NoError(t, r.h.change(s.ID, change))
	r.lose(t)()
	must.NotEq(t, before, r.h.sys.daemon())
	must.Eq(t, virt.ReasonShutdown, r.await(s.ID, isEnded).Reason)
}

// TestRealHost_KilledWithoutDaemon: libvirt kept what it wrote about a QEMU that is gone.
// Nobody may take it for one that runs, also if the agent starts with the daemon.
func TestRealHost_KilledWithoutDaemon(t *testing.T) {
	for name, isKnown := range map[string]bool{"known": true, "nothing written": false} {
		t.Run(name, func(t *testing.T) {
			r := newRealHost(t)
			s := r.start(r.dir)
			back := r.lose(t)
			pid := hostQEMU(s.ID)
			must.Positive(t, pid)
			must.NoError(t, unix.Kill(pid, unix.SIGKILL))
			must.NoError(t, r.h.sys.waitGone(t.Context(), s.ID, nil))
			must.True(t, r.h.sys.has(qemuDir+string(s.ID)+".xml"))
			if !isKnown {
				must.NoError(t, r.h.proofs.remove(s.ID))
			}
			back()
			agent, err := New(Config{NodeID: r.h.nodeID, RunDir: r.runDir + "/vm"}, r.h.log)
			must.NoError(t, err)
			t.Cleanup(agent.Close)
			begin := time.Now()
			for {
				state, err := agent.State(t.Context(), s.ID)
				must.NotEq(t, virt.PhaseRunning, state.Phase)
				if err == nil && state.Phase == virt.PhaseEnded {
					break
				}
				must.Less(t, 30*time.Second, time.Since(begin))
				time.Sleep(time.Millisecond)
			}
			t.Logf("the end is known after %v", time.Since(begin).Round(time.Millisecond))
			r.again("it starts again", func() error { return r.h.Start(t.Context(), s.ID) })
		})
	}
}

// TestRealHost_ShutdownWithoutDaemon: a guest that shuts down by itself has done its
// work, also if nobody saw it. Its QEMU waits for the daemon.
func TestRealHost_ShutdownWithoutDaemon(t *testing.T) {
	r := newRealHost(t)
	s := r.start(r.dir)
	c := r.console(s.ID)
	c.login()
	back := r.lose(t)
	c.say("sudo poweroff")
	c.until("Power down")
	state, err := r.h.State(t.Context(), s.ID)
	must.Error(t, err)
	must.Eq(t, virt.State{}, state)
	back()
	must.Eq(t, virt.ReasonShutdown, r.await(s.ID, isEnded).Reason)
}

// TestRealHost_VMWhileItRuns looks at what the host made of the definition.
func TestRealHost_VMWhileItRuns(t *testing.T) {
	r := newRealHost(t)
	owner := func() [2]uint32 {
		info, err := os.Stat(r.base)
		must.NoError(t, err)
		stat := info.Sys().(*syscall.Stat_t)
		return [2]uint32{stat.Uid, stat.Gid}
	}
	before := owner()
	first := r.startWith(r.dir, func(s *virt.Spec) { s.GuestAgent = true })
	second := r.start(r.dir)
	must.Eq(t, before, owner(), must.Sprint("libvirt gave the base to QEMU"))
	must.Eq(t, 0, before[0])

	pid := hostQEMU(first.ID)
	must.Positive(t, pid)
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	must.NoError(t, err)
	must.StrNotContains(t, string(status), "\nUid:\t0\t")
	group, err := r.h.sys.group(pid)
	must.NoError(t, err)
	must.StrContains(t, group, "/norcat13.slice/")
	limit, err := os.ReadFile(group + "/memory.max")
	must.NoError(t, err)
	must.Eq(t, strconv.FormatInt(first.LimitBytes, 10), strings.TrimSpace(string(limit)))

	must.NoError(t, r.h.SetCPUs(t.Context(), first.ID, virt.CPU{Weight: 777, Shared: []int{0}}))
	weight := func() string {
		text, _ := os.ReadFile(filepath.Dir(group) + "/cpu.weight")
		inner, _ := os.ReadFile(group + "/cpu.weight")
		return string(text) + string(inner)
	}
	must.StrContains(t, weight(), "777")
	pins, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	must.NoError(t, err)
	must.StrContains(t, string(pins), "Cpus_allowed_list:\t0\n")

	// The channel is open, and no agent is at its other end.
	err = r.h.PingGuest(t.Context(), first.ID)
	must.True(t, hasCode(err, golibvirt.ErrAgentUnresponsive), must.Sprint(err))

	t.Log("the guest reports its memory")
	for end := time.Now().Add(150 * time.Second); ; time.Sleep(time.Second) {
		u, err := r.h.Usage(t.Context(), first.ID)
		must.NoError(t, err)
		if u.GuestTotalBytes > 0 && u.GuestUsedBytes > 0 {
			t.Logf("%+v", *u)
			must.Less(t, uint64(first.MemoryBytes)+1, u.GuestTotalBytes)
			break
		}
		must.True(t, time.Now().Before(end), must.Sprint("the guest reports nothing"))
	}
	must.NoError(t, r.h.PowerOff(t.Context(), second.ID))
	must.Eq(t, before, owner())
}

// TestRealHost_Reasons ends real VMs past the driver. Each reason must still be
// there after a restart of the daemon, which forgets it.
func TestRealHost_Reasons(t *testing.T) {
	r := newRealHost(t)
	events, err := r.h.Events(t.Context())
	must.NoError(t, err)
	ends := map[virt.VMID]virt.Reason{}
	end := func(exp virt.Reason, how func(id virt.VMID, pid int)) {
		t.Helper()
		s := r.start(r.dir)
		how(s.ID, hostQEMU(s.ID))
		for event := range events {
			if event.ID == s.ID && event.State.Phase == virt.PhaseEnded {
				must.Eq(t, exp, event.State.Reason)
				break
			}
		}
		state := r.await(s.ID, isEnded)
		must.Eq(t, exp, state.Reason)
		ends[s.ID] = exp
	}
	signal := func(number syscall.Signal) func(virt.VMID, int) {
		return func(_ virt.VMID, pid int) {
			must.Positive(t, pid) // 0 would be this test
			must.NoError(t, unix.Kill(pid, number))
		}
	}
	end(virt.ReasonPowerOff, signal(unix.SIGTERM))
	end(virt.ReasonCrashed, signal(unix.SIGKILL))
	end(virt.ReasonOutOfMemory, func(id virt.VMID, pid int) {
		group, err := r.h.sys.group(pid)
		must.NoError(t, err)
		must.NoError(t, os.WriteFile(group+"/memory.max", []byte("20971520"), 0))
	})
	end(virt.ReasonPowerOff, func(id virt.VMID, _ int) { must.NoError(t, r.h.PowerOff(t.Context(), id)) })

	left := r.start(r.dir)
	back := r.lose(t)
	signal(unix.SIGTERM)(left.ID, hostQEMU(left.ID))
	ends[left.ID] = virt.ReasonPowerOff
	must.NoError(t, r.h.sys.waitGone(t.Context(), left.ID, nil))
	must.Eq(t, virt.State{Phase: virt.PhaseEnded, Reason: virt.ReasonPowerOff}, r.await(left.ID, isEnded))
	back()
	r.again("libvirt answers", func() error {
		_, err := r.h.List(t.Context())
		return err
	})
	for id, exp := range ends {
		must.Eq(t, exp, r.await(id, isEnded).Reason, must.Sprint("after a restart of the daemon"))
	}
}

// TestRealHost_NoSpace: the guest stands still when its disk is full, and goes on
// when there is space again.
func TestRealHost_NoSpace(t *testing.T) {
	dir := os.Getenv(hostSmallVariable)
	if dir == "" {
		t.Skipf("%s names no directory", hostSmallVariable)
	}
	r := newRealHost(t)
	s := r.start(dir)
	r.await(s.ID, func(state virt.State) bool { return state.Phase == virt.PhaseNoSpace })
	must.NoError(t, os.Remove(filepath.Join(dir, "filler")))
	r.await(s.ID, func(state virt.State) bool { return state.Phase == virt.PhaseRunning })
	time.Sleep(time.Second)
	state, err := r.h.State(t.Context(), s.ID)
	must.NoError(t, err)
	must.Eq(t, virt.PhaseRunning, state.Phase, must.Sprint("it stands still again"))
}

// TestRealHost_BIOSImage: also an image whose boot loader wants a screen starts
// with BIOS.
func TestRealHost_BIOSImage(t *testing.T) {
	image := os.Getenv(hostAgentImageVariable)
	if image == "" {
		t.Skipf("%s names no image", hostAgentImageVariable)
	}
	r := newRealHost(t)
	r.base = r.image(image, "bios.qcow2")
	s := r.startWith(r.dir, func(s *virt.Spec) { s.GuestAgent, s.MemoryBytes, s.LimitBytes = true, 1200<<20, 1700<<20 })
	r.again("the agent answers", func() error { return r.h.PingGuest(t.Context(), s.ID) })
}

// TestRealHost_NothingLeft: Remove also takes away what libvirt keeps for ever: the
// files of AppArmor and the log. The end of the log goes to that of the agent.
func TestRealHost_NothingLeft(t *testing.T) {
	list := func() (names []string) {
		for _, dir := range []string{"/etc/apparmor.d/libvirt", "/var/log/libvirt/qemu", "/run/libvirt/qemu"} {
			entries, err := os.ReadDir(dir)
			if !errors.Is(err, fs.ErrNotExist) {
				must.NoError(t, err)
			}
			for _, e := range entries {
				names = append(names, filepath.Join(dir, e.Name()))
			}
		}
		return names
	}
	r := newRealHost(t)
	var out bytes.Buffer
	r.h.log = hclog.New(&hclog.LoggerOptions{Output: &out})
	before := list()
	s := r.start(r.dir)
	must.Greater(t, len(before)+1, len(list()))
	pid := hostQEMU(s.ID)
	must.Positive(t, pid)
	must.NoError(t, unix.Kill(pid, unix.SIGKILL))
	must.Eq(t, virt.ReasonCrashed, r.await(s.ID, isEnded).Reason)
	must.NoError(t, r.h.Remove(t.Context(), s.ID))
	must.Eq(t, before, list())
	t.Log(out.String())
	must.StrContains(t, out.String(), "shutting down, reason=crashed")
	must.StrNotContains(t, out.String(), "-name guest=")
}

// confined says if AppArmor or SELinux holds the QEMU of a VM.
func (r *realHost) confined(id virt.VMID) bool {
	r.t.Helper()
	label, err := os.ReadFile(fmt.Sprintf("/proc/%d/attr/current", hostQEMU(id)))
	must.NoError(r.t, err)
	r.t.Logf("the label is %q", label)
	return bytes.HasPrefix(label, []byte("libvirt-")) || bytes.Contains(label, []byte(":svirt_t:"))
}

// TestRealHost_Confined: libvirt can have the setting that a VM is not confined. Its
// capabilities do not say it.
func TestRealHost_Confined(t *testing.T) {
	const config = "/etc/libvirt/qemu.conf"
	r := newRealHost(t)
	must.True(t, r.confined(r.start(r.dir).ID))
	if os.Getenv(hostConfigVariable) != "yes" {
		t.Skipf("%s does not allow a change of %s", hostConfigVariable, config)
	}
	before, err := os.ReadFile(config)
	must.NoError(t, err)
	_, service := daemonUnits(t)
	set := func(text []byte) {
		must.NoError(t, os.WriteFile(config, text, 0)) // it is there, so its rights stay
		systemctl(t, "restart", service)
		r.again("libvirt answers", func() error {
			_, err := r.h.List(context.Background())
			return err
		})
	}
	t.Cleanup(func() { set(before) })
	set(append(bytes.Clone(before), "\nsecurity_default_confined = 0\n"...))
	c, err := r.h.Capabilities(t.Context())
	must.NoError(t, err)
	must.True(t, c.Healthy, must.Sprint(c.Problem))
	must.True(t, r.confined(r.start(r.dir).ID))
}
