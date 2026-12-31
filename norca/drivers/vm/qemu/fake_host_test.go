// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// The other calls that the driver makes, by their numbers in the protocol.
const (
	callAgent          = 3
	callLookupUUID     = 24
	callHostVersion    = 4
	callCapabilities   = 7
	callCreate         = 9
	callXML            = 14
	callInfo           = 16
	callMemoryStats    = 159
	callScheduler      = 219
	callPinVCPU        = 225
	callUndefine       = 231
	callDestroy        = 234
	callResume         = 28
	callShutdown       = 258
	callMetadata       = 265
	callList           = 273
	callPinEmulator    = 279
	callCPUMap         = 293
	callDomainFeatures = 342
	callDefine         = 350
)

// daemonPID is the file with the number of the daemon.
const daemonPID = "/run/libvirt/qemu/driver.pid"

// said is what libvirt writes into the log of a VM at the end of a run.
func said(reason string) string {
	return "2026-01-02 03:05:06.789+0000: shutting down, reason=" + reason + "\n"
}

// fakeHost is a libvirt with its domains, and the files that such a host has.
// Its guests boot at once, and shut down when they are asked.
type fakeHost struct {
	*daemon
	t    testing.TB
	root string

	capabilities, features string
	libvirt                uint64
	bootID                 string // guarded by lock, as all below
	kernel                 []string
	free                   uint64

	lock    sync.Mutex
	domains map[string]*fakeDomain
	lastPID int
	lastID  byte
}

type fakeDomain struct {
	dom    golibvirt.Domain
	text   string // the definition
	meta   string // the element of Norca, or empty
	agent  bool
	vcpus  int
	disks  []string
	state  golibvirt.DomainState
	reason int32
	pid    int
	weight uint64
	flags  uint32         // of the last change of the cores
	pins   map[int][]byte // -1 is the emulator

	transient bool // it runs without a definition, and is gone when it ends
}

func newFakeHost(t testing.TB) *fakeHost {
	f := &fakeHost{
		daemon: newDaemon(), t: t, root: t.TempDir(), libvirt: 9_000_000, bootID: "boot-1", lastPID: 1000,
		capabilities: testFile(t, "capabilities-debian.xml"), features: testFile(t, "domain-debian.xml"),
		domains: map[string]*fakeDomain{},
	}
	f.daemon.host = f.reply
	f.write("/dev/kvm", "")
	f.write("/sys/fs/cgroup/cgroup.controllers", "cpu memory\n")
	f.write("/sys/module/apparmor/parameters/enabled", "Y\n")
	f.write("/proc/sys/fs/protected_hardlinks", "1\n")
	f.write("/run/systemd/system/x", "")
	f.write(daemonPID, "500\n")
	return f
}

func testFile(t testing.TB, name string) string {
	t.Helper()
	text, err := os.ReadFile(filepath.Join("testdata", name))
	must.NoError(t, err)
	return string(text)
}

// hypervisor returns the driver as a client that just started has it.
func (f *fakeHost) hypervisor(runDir string) *Hypervisor {
	h, err := New(Config{NodeID: "node-1", RunDir: runDir}, hclog.NewNullLogger())
	must.NoError(f.t, err)
	h.pool.dial = f.dial
	h.sys = system{root: f.root}
	h.lastRun = h.sys.lastRun
	h.boot = func() (string, error) {
		f.lock.Lock()
		defer f.lock.Unlock()
		return f.bootID, nil
	}
	h.kernelLog = func(each func(string)) error {
		f.lock.Lock()
		defer f.lock.Unlock()
		for _, message := range f.kernel {
			each(message)
		}
		return nil
	}
	h.free = func(string) (uint64, error) {
		f.lock.Lock()
		defer f.lock.Unlock()
		return f.free, nil
	}
	h.spacePause = 10 * time.Millisecond
	f.t.Cleanup(func() {
		f.releaseAll()
		h.Close()
	})
	return h
}

func (f *fakeHost) write(path, text string) {
	path = filepath.Join(f.root, path)
	must.NoError(f.t, os.MkdirAll(filepath.Dir(path), 0o755))
	must.NoError(f.t, os.WriteFile(path, []byte(text), 0o644))
}

func (f *fakeHost) remove(path string) {
	must.NoError(f.t, os.RemoveAll(filepath.Join(f.root, path)))
}

// unreadable makes each read of a file fail, until the returned function is called.
func (f *fakeHost) unreadable(path string) (back func()) {
	path = filepath.Join(f.root, path)
	must.NoError(f.t, os.Rename(path, path+".away"))
	must.NoError(f.t, os.Mkdir(path, 0o755))
	return func() {
		must.NoError(f.t, os.Remove(path))
		must.NoError(f.t, os.Rename(path+".away", path))
	}
}

func (f *fakeHost) pidOf(name string) (pid int) {
	f.on(name, func(d *fakeDomain) { pid = d.pid })
	return pid
}

func (f *fakeHost) appendLog(name, text string) {
	path := "/var/log/libvirt/qemu/" + name + ".log"
	old, _ := os.ReadFile(filepath.Join(f.root, path))
	f.write(path, string(old)+text)
}

// alive looks for the process.
func (f *fakeHost) alive(name string) bool {
	f.lock.Lock()
	defer f.lock.Unlock()
	d := f.domains[name]
	return d != nil && d.pid > 0
}

func stat(pid int, state string, start uint64) string {
	threads := 5
	if state == "Z" {
		threads = 1
	}
	return fmt.Sprintf("%d (qemu (x) y) %s 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 %d 0 %d 0 0", pid, state, threads, start)
}

func (f *fakeHost) run(d *fakeDomain) {
	f.lastPID++
	d.pid, d.state, d.reason = f.lastPID, golibvirt.DomainRunning, 1
	dir := fmt.Sprintf("/proc/%d/", d.pid)
	f.write(dir+"stat", stat(d.pid, "S", uint64(d.pid)*10))
	f.write(dir+"comm", "qemu (x) y\n")
	f.write(dir+"cmdline", "/usr/bin/qemu-system-x86_64\x00-name\x00guest="+d.dom.Name+",debug-threads=on\x00-S\x00")
	f.write(dir+"cgroup", "0::/norcavm.slice/"+d.dom.Name+"/libvirt/emulator\n")
	f.write("/sys/fs/cgroup/norcavm.slice/"+d.dom.Name+"/libvirt/memory.current", "4096\n")
	f.write("/sys/fs/cgroup/norcavm.slice/"+d.dom.Name+"/libvirt/cpu.stat", "usage_usec 1500\nuser_usec 1000\n")
	f.write("/run/libvirt/qemu/"+d.dom.Name+".pid", strconv.Itoa(d.pid))
	f.appendLog(d.dom.Name, fmt.Sprintf("2026-01-02 03:04:05.%03d+0000: starting up libvirt version: 9.0.0\n", d.pid%1000))
}

// gone takes the process away. libvirt does not see it yet.
func (f *fakeHost) gone(d *fakeDomain) {
	if d.pid > 0 {
		f.remove(fmt.Sprintf("/proc/%d", d.pid))
		f.remove("/run/libvirt/qemu/" + d.dom.Name + ".pid")
	}
	d.pid = 0
}

func (f *fakeHost) end(d *fakeDomain, reason golibvirt.DomainShutoffReason, detail golibvirt.DomainEventStoppedDetailType) {
	f.gone(d)
	d.state, d.reason = golibvirt.DomainShutoff, int32(reason)
	if d.transient {
		delete(f.domains, d.dom.Name)
	}
	f.emitFor(d.dom, int32(golibvirt.DomainEventStopped), int32(detail))
}

// on changes a domain as the host would do it.
func (f *fakeHost) on(name string, change func(d *fakeDomain)) {
	f.lock.Lock()
	defer f.lock.Unlock()
	change(f.domains[name])
}

// reboot ends all guests, and with them everything in memory.
func (f *fakeHost) reboot(runDir string) {
	f.stop()
	f.lock.Lock()
	defer f.lock.Unlock()
	for _, d := range f.domains {
		f.gone(d)
		d.state, d.reason = golibvirt.DomainShutoff, int32(golibvirt.DomainShutoffUnknown)
	}
	must.NoError(f.t, os.RemoveAll(runDir))
	f.bootID += "+"
	f.start()
}

var (
	errOff      = &golibvirt.Error{Code: uint32(golibvirt.ErrOperationInvalid), Message: "domain is not running"}
	errMissing  = &golibvirt.Error{Code: uint32(golibvirt.ErrNoDomain), Message: "Domain not found"}
	errInternal = &golibvirt.Error{Code: uint32(golibvirt.ErrInternalError), Message: "it does not work"}
)

func (f *fakeHost) reply(proc uint32, args []byte) (out []byte, e *golibvirt.Error) {
	f.lock.Lock()
	defer f.lock.Unlock()
	number := func(v any) { out, _ = binary.Append(out, binary.BigEndian, v) }
	take := func() string {
		n := binary.BigEndian.Uint32(args)
		text := string(args[4 : 4+n])
		args = args[4+(n+3)/4*4:]
		return text
	}
	domain := func(d *fakeDomain) {
		out = append(out, xdrString(d.dom.Name)...)
		out = append(out, d.dom.UUID[:]...)
		number(int32(-1))
	}

	switch proc {
	case callVersion:
		number(f.libvirt)
		return out, nil
	case callHostVersion:
		number(uint64(7_002_022))
		return out, nil
	case callCapabilities:
		return xdrString(f.capabilities), nil
	case callDomainFeatures:
		if f.features == "" {
			return nil, errInternal
		}
		return xdrString(f.features), nil
	case callCPUMap:
		number([]uint32{2, 0x0F000000, 4, 16})
		return out, nil
	case callList:
		number(uint32(len(f.domains)))
		for _, d := range f.domains {
			domain(d)
		}
		number(uint32(len(f.domains)))
		return out, nil
	case callDefine:
		return f.define(take(), domain, func() []byte { return out })
	}

	if proc == callLookupUUID {
		for _, d := range f.domains {
			if string(args[:16]) == string(d.dom.UUID[:]) {
				domain(d)
				return out, nil
			}
		}
		return nil, errMissing
	}

	// All others begin with the domain. A lookup has only the name.
	d := f.domains[take()]
	if d == nil {
		return nil, errMissing
	}
	if proc != callLookup {
		if string(args[:16]) != string(d.dom.UUID[:]) {
			return nil, errMissing
		}
		args = args[20:]
	}
	off := d.state == golibvirt.DomainShutoff
	switch proc {
	case callLookup:
		domain(d)
	case callState:
		number([]int32{int32(d.state), d.reason})
	case callMetadata:
		if d.meta == "" {
			return nil, &golibvirt.Error{Code: uint32(golibvirt.ErrNoDomainMetadata), Message: "no metadata"}
		}
		out = xdrString(d.meta)
	case callInfo:
		number([]uint32{uint32(d.state), 0, 0, 0, 0, uint32(d.vcpus), 0, 0})
	case callCreate:
		if !off {
			return nil, errOff
		}
		for _, disk := range d.disks {
			if _, err := os.Stat(disk); err != nil {
				d.reason = int32(golibvirt.DomainShutoffFailed)
				f.emitFor(d.dom, int32(golibvirt.DomainEventStopped), int32(golibvirt.DomainEventStoppedFailed))
				return nil, errInternal
			}
		}
		f.run(d)
		f.emitFor(d.dom, int32(golibvirt.DomainEventStarted), 0)
	case callDestroy, callShutdown:
		if off {
			return nil, errOff
		}
		if proc == callShutdown {
			f.end(d, golibvirt.DomainShutoffShutdown, golibvirt.DomainEventStoppedShutdown)
		} else {
			f.end(d, golibvirt.DomainShutoffDestroyed, golibvirt.DomainEventStoppedDestroyed)
		}
	case callXML:
		out = xdrString(d.text)
	case callResume:
		d.state = golibvirt.DomainRunning
		f.emitFor(d.dom, int32(golibvirt.DomainEventResumed), 0)
	case callUndefine:
		if d.transient = !off; off {
			delete(f.domains, d.dom.Name)
		}
	case callAgent:
		switch command := take(); {
		case off:
			return nil, errOff
		case !d.agent:
			return nil, &golibvirt.Error{Code: uint32(golibvirt.ErrAgentUnresponsive), Message: "no agent"}
		case command == agentShutdown:
			f.end(d, golibvirt.DomainShutoffShutdown, golibvirt.DomainEventStoppedShutdown)
			return nil, &golibvirt.Error{Code: uint32(golibvirt.ErrAgentCommandTimeout), Message: "no answer"}
		}
		number(uint32(1))
		out = append(out, xdrString(`{"return":{}}`)...)
	case callMemoryStats:
		if off {
			return nil, errOff
		}
		number(uint32(2))
		for tag, kib := range map[int32]uint64{statAvailable: 100, statUsable: 30} {
			number(tag)
			number(kib)
		}
	case callScheduler:
		number(uint32(0))
		d.weight = binary.BigEndian.Uint64(args[len(args)-12:])
		d.flags = binary.BigEndian.Uint32(args[len(args)-4:])
		out = nil
	case callPinEmulator:
		d.pins[-1] = []byte(take())
	case callPinVCPU:
		vcpu := int(binary.BigEndian.Uint32(args))
		args = args[4:]
		d.pins[vcpu] = []byte(take())
	default:
		f.t.Errorf("the driver made a call that the host does not know: %d", proc)
		return nil, errInternal
	}
	return out, nil
}

func (f *fakeHost) define(text string, domain func(*fakeDomain), out func() []byte) ([]byte, *golibvirt.Error) {
	var doc domainDoc
	var meta struct {
		Metadata struct {
			Inner string `xml:",innerxml"`
		} `xml:"metadata"`
	}
	if xml.Unmarshal([]byte(text), &doc) != nil || xml.Unmarshal([]byte(text), &meta) != nil {
		return nil, errInternal
	}
	d := f.domains[doc.Name]
	if d == nil {
		d = &fakeDomain{state: golibvirt.DomainShutoff}
		f.domains[doc.Name] = d
	} else if uuidOf(d.dom) != doc.UUID {
		return nil, errInternal
	}
	id, _ := hex.DecodeString(strings.ReplaceAll(doc.UUID, "-", ""))
	d.dom = golibvirt.Domain{Name: doc.Name, UUID: golibvirt.UUID(id), ID: -1}
	d.text = text
	d.meta, d.vcpus, d.agent = meta.Metadata.Inner, doc.VCPU.Value, len(doc.Devices.Channels) > 0
	d.disks, d.pins, d.weight = nil, map[int][]byte{}, doc.CPUTune.Shares
	for _, disk := range doc.Devices.Disks {
		d.disks = append(d.disks, disk.Source.File)
	}
	domain(d)
	return out(), nil
}

func writeFile(path, text string) error { return os.WriteFile(path, []byte(text), 0o600) }
