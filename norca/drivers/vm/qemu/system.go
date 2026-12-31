// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// system reads the files of the host. Tests give it another root.
type system struct{ root string }

func (s system) path(path string) string { return filepath.Join(s.root, path) }

func (s system) read(path string) string {
	text, _ := os.ReadFile(s.path(path))
	return strings.TrimSpace(string(text))
}

func (s system) has(path string) bool {
	_, err := os.Stat(s.path(path))
	return err == nil
}

// bootID is another one after each restart of the host.
func (s system) bootID() (string, error) {
	id := s.read("/proc/sys/kernel/random/boot_id")
	if id == "" {
		return "", errors.New("the boot ID of the host cannot be read")
	}
	return id, nil
}

// process says if a process is there, and when it started, in the ticks of the
// kernel. Only the answer "there is no such process" means that it is gone. After
// each other error nobody knows it.
func (s system) process(pid int) (start uint64, alive bool, err error) {
	text, err := os.ReadFile(s.path(fmt.Sprintf("/proc/%d/stat", pid)))
	if isGone(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	// The name of the program is in brackets, and can have spaces and brackets.
	fields := strings.Fields(string(text[bytes.LastIndexByte(text, ')')+1:]))
	if len(fields) < 20 {
		return 0, false, fmt.Errorf("the state of the process %d cannot be read", pid)
	}
	// One that ended and was not collected yet does nothing any more. But the state
	// is that of the first thread, and the others can still write.
	if isZombie := fields[0] == "Z" || fields[0] == "X"; isZombie && fields[17] == "1" {
		return 0, false, nil
	}
	start, err = strconv.ParseUint(fields[19], 10, 64)
	return start, err == nil, err
}

// isGone is for the files of a process. One that ends during the read gives ESRCH.
func isGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

const qemuDir = "/run/libvirt/qemu/"

// qemu returns the QEMU of a VM, as libvirt wrote it down, or 0.
func (s system) qemu(id virt.VMID) (pid int, start uint64, err error) {
	text, err := os.ReadFile(s.path(qemuDir + string(id) + ".pid"))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	pid, err = strconv.Atoi(strings.TrimSpace(string(text)))
	if err != nil {
		return 0, 0, err
	}
	start, alive, err := s.process(pid)
	if err != nil || !alive {
		return 0, 0, err
	}
	// The file can be an old one, and the number belong to another process now.
	line, err := os.ReadFile(s.path(fmt.Sprintf("/proc/%d/cmdline", pid)))
	if isGone(err) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	for arg := range strings.SplitSeq(string(line), "\x00") {
		if name, _, _ := strings.Cut(arg, ","); name == "guest="+string(id) {
			return pid, start, nil
		}
	}
	if len(line) == 0 {
		return 0, 0, fmt.Errorf("the process %d has no command line", pid) // its first thread has ended
	}
	return 0, 0, nil
}

// living returns the number of the QEMU of this VM, or 0 if there is none. After
// an error it can be there.
func (s system) living(id virt.VMID, p *proof) (int, error) {
	pid, err := s.search(id, p)
	if err != nil {
		return 0, fmt.Errorf("it cannot be read if its QEMU is gone: %w", err)
	}
	return pid, nil
}

func (s system) search(id virt.VMID, p *proof) (int, error) {
	if p != nil && p.PID > 0 {
		start, alive, err := s.process(p.PID)
		if err != nil {
			return 0, err
		}
		if alive && start == p.PIDStart {
			return p.PID, nil
		}
	}
	pid, _, err := s.qemu(id)
	return pid, err
}

// goneLimit is how long a QEMU has to go away after libvirt ended it.
const goneLimit = 5 * time.Second

// gone returns an error if the QEMU of this VM is there, or can be there.
func (s system) gone(id virt.VMID, p *proof) error {
	pid, err := s.living(id, p)
	if err == nil && pid > 0 {
		// libvirt can have lost it, and then no call of libvirt ends it.
		err = fmt.Errorf("%w: if it does not go away, end the process %d by hand", errQEMULeft, pid)
	}
	return err
}

// waitGone waits a short time until no QEMU of this VM is there.
func (s system) waitGone(ctx context.Context, id virt.VMID, p *proof) error {
	limit := time.NewTimer(goneLimit)
	defer limit.Stop()
	again := time.NewTicker(20 * time.Millisecond)
	defer again.Stop()
	for {
		err := s.gone(id, p)
		if err == nil {
			return nil
		}
		select {
		case <-again.C:
		case <-limit.C:
			return err
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		}
	}
}

// written returns the VMs that libvirt wrote a QEMU down for.
func (s system) written() (ids []virt.VMID, err error) {
	entries, err := os.ReadDir(s.path(qemuDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), ".pid"); ok && strings.HasPrefix(id, idPrefix) {
			ids = append(ids, virt.VMID(id))
		}
	}
	return ids, err
}

var (
	qemuStarted  = " starting up libvirt version"
	qemuSignaled = regexp.MustCompile(`terminating on signal \d+ from pid (\d+) \(([^)]*)`)
	// The kernel cuts the name of the program to 15 characters.
	memoryKill = regexp.MustCompile(`Killed process (\d+) \(qemu`)
)

// daemons are the programs of libvirt that run QEMU.
var daemons = map[string]bool{"libvirtd": true, "virtqemud": true}

const maxLogTail = 64 << 10

// endedByHost says if a program of the host ended the last QEMU of this VM with
// a signal. QEMU itself names the sender in its log. After a shutdown by the
// guest this is the daemon of libvirt.
func (s system) endedByHost(id virt.VMID) bool {
	file, err := os.Open(s.path("/var/log/libvirt/qemu/" + string(id) + ".log"))
	if err != nil {
		return false
	}
	defer file.Close()
	if info, err := file.Stat(); err == nil && info.Size() > maxLogTail {
		_, _ = file.Seek(-maxLogTail, io.SeekEnd)
	}
	text, _ := io.ReadAll(io.LimitReader(file, maxLogTail))
	last := string(text[max(0, strings.LastIndex(string(text), qemuStarted)):])
	for _, m := range qemuSignaled.FindAllStringSubmatch(last, -1) {
		// With SELinux QEMU cannot see the name of the sender, only its number.
		if !daemons[filepath.Base(m[2])] && !daemons[s.read("/proc/"+m[1]+"/comm")] {
			return true
		}
	}
	return false
}

// removeAppArmor deletes the two files that libvirt keeps for each domain that
// ever ran.
func (s system) removeAppArmor(uuid string) error {
	if !uuidText.MatchString(uuid) {
		return nil
	}
	profile := s.path("/etc/apparmor.d/libvirt/libvirt-" + uuid)
	return errors.Join(removeFile(profile), removeFile(profile+".files"))
}

var uuidText = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// makePartition makes the control group of the VMs. With systemd libvirt does
// it, and without it the group has to be there before the first VM.
func (s system) makePartition(partition string) error {
	if s.has("/run/systemd/system") {
		return nil
	}
	err := os.Mkdir(s.path("/sys/fs/cgroup"+partition+".partition"), 0o755)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("making the control group for VMs: %w", err)
	}
	return nil
}

// group returns the control group with the memory and the CPU time of a QEMU.
// libvirt puts the process into a child of it.
func (s system) group(pid int) (string, error) {
	for line := range strings.Lines(s.read(fmt.Sprintf("/proc/%d/cgroup", pid))) {
		if path, ok := strings.CutPrefix(strings.TrimSpace(line), "0::"); ok {
			return s.path("/sys/fs/cgroup" + strings.TrimSuffix(path, "/emulator")), nil
		}
	}
	return "", errors.New("the control group of the VM cannot be read")
}

// killedForMemory says if the kernel ended this process for its memory. An older
// QEMU could have had the same number. But the times in the log have a clock of
// their own, so they cannot be compared with the start of the process.
func killedForMemory(pid int, log func(func(string)) error) bool {
	killed := false
	_ = log(func(message string) {
		// "6,1234,5678901,-;Memory cgroup out of memory: Killed process 42 (qemu-kvm) ..."
		m := memoryKill.FindStringSubmatch(message)
		killed = killed || m != nil && m[1] == strconv.Itoa(pid)
	})
	return killed
}
