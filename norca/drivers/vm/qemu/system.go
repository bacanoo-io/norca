// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	if pid, err = strconv.Atoi(strings.TrimSpace(string(text))); err != nil {
		return s.byName(id) // libvirt did not write it to the end
	}
	// The file can be an old one, and the number belong to another process now.
	isIt, start, err := s.runs(pid, id)
	if err != nil {
		return 0, 0, fmt.Errorf("the QEMU of %s: %w", id, err)
	}
	if !isIt {
		return 0, 0, nil
	}
	return pid, start, nil
}

// byName looks at all processes of the host.
func (s system) byName(id virt.VMID) (pid int, start uint64, err error) {
	entries, err := os.ReadDir(s.path("/proc"))
	if err != nil {
		return 0, 0, err
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		isIt, start, err := s.runs(pid, id)
		if err != nil {
			return 0, 0, fmt.Errorf("the number of the QEMU of %s cannot be read, and: %w", id, err)
		}
		if isIt {
			return pid, start, nil
		}
	}
	return 0, 0, nil
}

// runs says if a process is the QEMU of a VM.
func (s system) runs(pid int, id virt.VMID) (isIt bool, start uint64, err error) {
	start, alive, err := s.process(pid)
	if err != nil || !alive {
		return false, 0, err
	}
	line, err := os.ReadFile(s.path(fmt.Sprintf("/proc/%d/cmdline", pid)))
	if isGone(err) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, err
	}
	for arg := range strings.SplitSeq(string(line), "\x00") {
		if name, _, _ := strings.Cut(arg, ","); name == "guest="+string(id) {
			return true, start, nil
		}
	}
	// A QEMU has no command line any more when its first thread has ended. A thread
	// of the kernel never has one.
	if len(line) == 0 && strings.HasPrefix(s.read(fmt.Sprintf("/proc/%d/comm", pid)), "qemu") {
		return false, 0, fmt.Errorf("the process %d has no command line", pid)
	}
	return false, 0, nil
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

// Running returns the VMs of this host whose QEMU runs, or can run, without a question to
// libvirt. They are those of all node IDs. runDir is that of Config.
func Running(runDir string) ([]virt.VMID, error) { return running(system{root: "/"}, proofs{runDir}) }

func running(s system, all proofs) ([]virt.VMID, error) {
	known, err := all.all()
	if err != nil {
		return nil, err
	}
	// The directory of the agent can be lost.
	written, err := s.written()
	if err != nil {
		return nil, err
	}
	ids := slices.Compact(slices.Sorted(slices.Values(append(known, written...))))
	return slices.DeleteFunc(ids, func(id virt.VMID) bool {
		p, _ := all.load(id)
		return s.gone(id, p) == nil
	}), nil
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
	// QEMU leaves the sender out if the kernel gives it no number.
	qemuSignaled = regexp.MustCompile(`terminating on signal \d+(?: from pid (\d+) \(([^)]*)|\r?\n)`)
	// The kernel cuts the name of the program to 15 characters.
	memoryKill = regexp.MustCompile(`Killed process (\d+) \(qemu`)
)

// daemons are the programs of libvirt that run QEMU.
var daemons = map[string]bool{"libvirtd": true, "virtqemud": true}

// daemon returns the number of the daemon that has the VMs now, or 0.
func (s system) daemon() int {
	pid, _ := strconv.Atoi(s.read(qemuDir + "driver.pid"))
	return pid
}

// auditNames says if the audit of the host has a process as the daemon that saw the
// guest of this VM shut down. An earlier VM of the task has the same name, but another
// UUID. It is only for what nobody saw, because the file can be long.
func (s system) auditNames(id virt.VMID, p *proof, pid string) bool {
	if p == nil {
		return false
	}
	words := []string{" pid=" + pid + " ", " op=stop ", " reason=shutdown ", ` vm="` + string(id) + `" `, " uuid=" + p.UUID + " "}
	for _, name := range []string{"audit.log", "audit.log.1"} {
		file, err := os.Open(s.path("/var/log/audit/" + name))
		if err != nil {
			continue
		}
		defer file.Close()
		for lines := bufio.NewScanner(file); lines.Scan(); {
			line := lines.Text()
			if strings.HasPrefix(line, "type=VIRT_CONTROL ") &&
				!slices.ContainsFunc(words, func(word string) bool { return !strings.Contains(line, word) }) {
				return true
			}
		}
	}
	return false
}

// lastEnd reads in the log of a VM how its QEMU ended. QEMU names the sender of a
// signal, and libvirt writes its reason down before it forgets it.
func (s system) lastEnd(id virt.VMID, p *proof) (c clues) {
	run := s.runOf(id, p)
	before, now := 0, s.daemon()
	if p != nil {
		before = p.Daemon
	}
	for _, m := range qemuSignaled.FindAllStringSubmatch(run, -1) {
		// With SELinux QEMU cannot see the name of the sender, only its number. A
		// daemon without work ends by itself, so its number has to be known.
		sender, _ := strconv.Atoi(m[1])
		name := s.read("/proc/" + m[1] + "/comm")
		switch {
		case sender == 0:
			c.bySomebody = true
		case daemons[filepath.Base(m[2])], sender == before, sender == now, daemons[name]:
			c.byDaemon = true
		case m[2] != "<unknown process>", before > 0 && before == now:
			c.byHost = true
		case s.auditNames(id, p, m[1]):
			c.byDaemon = true
		case name != "":
			c.byHost = true
		default:
			c.bySomebody = true
		}
	}
	if ends := runEnded.FindAllStringSubmatch(run, -1); len(ends) > 0 {
		c.said = writtenReasons[ends[len(ends)-1][1]]
	}
	return c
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
