// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux && vmhost

package hosttest

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
)

func TestHost_Life(t *testing.T) {
	b := onlyCirros(t)
	p := b.process()
	v := b.task()
	begin := time.Now()
	p.start(v)
	t.Logf("StartTask took %v with the load of the image", time.Since(begin))
	c := p.console(v)
	c.until("login:")
	t.Logf("%v after the start the console says login", time.Since(begin))
	must.StrContains(t, v.ssh(t, "ip route"), "default via 192.0.0.1")
	must.Eq(t, "running", p.must(&order{Do: "status", StartID: v.StartID}).Text)

	ended := p.ask(&order{Do: "wait", StartID: v.StartID, Timeout: 5 * time.Minute})
	begin = time.Now()
	p.must(&order{Do: "stop", StartID: v.StartID, Timeout: 30 * time.Second})
	t.Logf("the guest took %v to shut down", time.Since(begin))
	must.Zero(t, qemuOf(t, v.AllocID))
	a := <-ended
	must.NotNil(t, a.Exit)
	must.Zero(t, a.Exit.ExitCode)
	must.NoError(t, a.Exit.Err)
}

// after says when a start has come to a step: the step before has left something.
func (b *bench) after(step string, v *vmTask) func() bool {
	some := func(pattern string) func() bool {
		return func() bool { found, _ := filepath.Glob(pattern); return len(found) > 0 }
	}
	return map[string]func() bool{
		"remove-old": some(filepath.Join(b.with.Pool, "images", "*")),
		"disk":       some(filepath.Join(b.with.Pool, "images", "*")),
		"network":    some(filepath.Join(b.with.Pool, "vms", string(v.id()), "disk.json")),
		"seed": func() bool {
			out, _ := exec.Command("ip", "-n", filepath.Base(v.Namespace), "-o", "link").Output()
			return strings.Contains(string(out), "vm0")
		},
		"define": some(filepath.Join("/run/norca/vm", v.AllocID, "*.seed")),
		"start":  func() bool { return exec.Command("virsh", "-q", "dominfo", string(v.id())).Run() == nil },
		"return": func() bool { return len(qemus()[string(v.id())]) > 0 },
	}[step]
}

var startSteps = []string{"remove-old", "disk", "network", "seed", "define", "start", "return"}

// The agent is killed at each step of a start. The next one ends what is left, or starts the
// task again, and there are never two QEMU for one task.
func TestHost_AgentEndsAtEachStep(t *testing.T) {
	b := onlyCirros(t)
	for _, step := range startSteps {
		for _, again := range []bool{false, true} {
			v := b.task()
			p := b.process("NORCA_VM_WAIT_AT=" + step)
			answer := p.ask(&order{Do: "start", Task: v})
			await(t, "the start is at "+step, guestTime, func() (bool, any) {
				select {
				case a := <-answer:
					t.Fatalf("%s: the start has ended: %s", step, a.Error)
				default:
				}
				return b.after(step, v)(), step
			})
			time.Sleep(time.Second)
			hadVM := qemuOf(t, v.AllocID)
			must.Eq(t, step == "return", hadVM != 0, must.Sprint(step))
			p.kill()

			p = b.process()
			if again {
				v.again()
				p.start(v)
				pid := qemuOf(t, v.AllocID)
				must.Positive(t, pid)
				must.NotEq(t, hadVM, pid)
				p.end(v)
			} else {
				a := p.must(&order{Do: "leftover", Task: v})
				must.Eq(t, strconv.FormatBool(step == "return"), a.Text, must.Sprint(step))
				must.Zero(t, qemuOf(t, v.AllocID))
			}
			must.False(t, b.after("network", v)(), must.Sprintf("%s: the root disk is left", step))
			must.False(t, b.after("start", v)(), must.Sprintf("%s: the definition is left", step))
			must.False(t, b.after("define", v)(), must.Sprintf("%s: the seed is left", step))
			p.kill()
		}
	}
}

// The daemon of libvirt is killed, stopped or stands still while a VM starts.
func TestHost_LibvirtEndsAtEachStep(t *testing.T) {
	b := onlyCirros(t)
	p := b.process()
	first := b.task() // so that the image is there
	p.start(first)
	goesOn := qemuOf(t, first.AllocID)
	for _, way := range []string{"kill", "stop", "pause"} {
		for _, step := range []string{"network", "define", "start", "return"} {
			v := b.task()
			answer := p.ask(&order{Do: "start", Task: v})
			at := b.after(step, v)
			for end := time.Now().Add(time.Minute); !at() && time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
			}
			back := disturb(t, way)
			time.Sleep(4 * time.Second)
			back()
			a := <-answer
			await(t, "the driver finds libvirt again", time.Minute, func() (bool, any) {
				_, err := p.do(&order{Do: "vms", Timeout: 20 * time.Second})
				return err == nil, err
			})
			t.Logf("%s at %s: %q", way, step, a.Error)
			if a.Error != "" {
				v.again()
				p.must(&order{Do: "start", Task: v})
			}
			must.Positive(t, qemuOf(t, v.AllocID))
			must.Eq(t, "running", p.must(&order{Do: "status", StartID: v.StartID}).Text)
			p.end(v)
			must.Eq(t, goesOn, qemuOf(t, first.AllocID))
			time.Sleep(4 * time.Second) // systemd starts a service only a few times in 10 s
		}
	}
}

// disturb takes the daemon of libvirt away. The function that it returns brings it back.
func disturb(t testing.TB, way string) (back func()) {
	t.Helper()
	if way == "stop" {
		return stopLibvirt(t)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(command(t, "systemctl", "show", "-p", "MainPID", "--value", daemonName()+".service")))
	must.NoError(t, err)
	if pid == 0 {
		return func() {} // it has gone by itself, and its socket starts it again
	}
	if way == "kill" {
		must.NoError(t, syscall.Kill(pid, syscall.SIGKILL))
		return func() { command(t, "systemctl", "start", daemonName()+".service") }
	}
	must.NoError(t, syscall.Kill(pid, syscall.SIGSTOP))
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGCONT) })
	return func() { must.NoError(t, syscall.Kill(pid, syscall.SIGCONT)) }
}

// A guest that counts sees no gap and no step back while the agent and libvirt start again.
func TestHost_GuestGoesOn(t *testing.T) {
	b := onlyCirros(t)
	p := b.process()
	v := b.task()
	state := p.start(v)
	v.ssh(t, `cat >/tmp/run.sh <<'S'
n=0
while :; do n=$((n+1)); read up rest </proc/uptime; echo "$n ${up%.*}" >>/tmp/counts; sleep 1; done
S
nohup sh /tmp/run.sh >/dev/null 2>&1 &`)
	pid := qemuOf(t, v.AllocID)
	for range 3 {
		time.Sleep(5 * time.Second)
		p.kill()
		disturb(t, "kill")()
		time.Sleep(5 * time.Second)
		p = b.process()
		p.recover(v, state)
		must.StrContains(t, v.ssh(t, askDHCP), "'192.0.0.2'")
		must.Eq(t, pid, qemuOf(t, v.AllocID))
	}
	lines := strings.Split(strings.TrimSpace(v.ssh(t, "cat /tmp/counts")), "\n")
	last, lastTime := 0, 0
	for _, line := range lines {
		var n, up int
		_, err := fmt.Sscan(line, &n, &up)
		must.NoError(t, err, must.Sprint(line))
		must.Eq(t, last+1, n)
		if last > 0 {
			must.Between(t, lastTime, up, lastTime+3, must.Sprintf("the guest stood still at %d", n))
		}
		last, lastTime = n, up
	}
	must.Greater(t, 25, last)
}

// base returns the file of the cache with an image.
func (b *bench) base(image string) string {
	return filepath.Join(b.with.Pool, "images", strings.TrimPrefix(b.images.digests[image], "sha256:")+".qcow2")
}

// The base image of two VMs belongs to the agent as before, whichever VM ends or starts.
func TestHost_OneBase(t *testing.T) {
	b := onlyCirros(t)
	p := b.process()
	file := b.base("cirros.qcow2")
	base := func() string {
		label := make([]byte, 256)
		n, _ := syscall.Getxattr(file, "security.selinux", label) // none without SELinux
		return strings.TrimSpace(command(t, "stat", "-c", "%U:%G %a", file)) + " " + strings.Trim(string(label[:max(n, 0)]), "\x00")
	}
	one, two := b.task(), b.task()
	p.start(one)
	first := base()
	t.Logf("the base while one VM runs: %s", first)
	must.True(t, strings.HasPrefix(first, "root:") && strings.Contains(first, " 640 "), must.Sprint(first))
	p.start(two)
	for _, v := range []*vmTask{one, two} {
		must.StrContains(t, v.ssh(t, "sudo dd if=/dev/vda of=/dev/null bs=1M count=100 2>&1 && dmesg | grep -ci 'i/o error' || true"), "0\n")
		must.Eq(t, first, base())
	}
	p.end(one)
	must.Eq(t, first, base())
	one.again()
	p.must(&order{Do: "start", Task: one})
	one.ssh(t, "true")
	two.ssh(t, "true")
	must.Eq(t, first, base())
	p.end(two)
	p.end(one)
	must.Eq(t, first, base())
}

// The file of a full disk is larger than the disk, and a file that is packed well needs a
// second try. Neither must end at the limit that the driver gives to qemu-img.
func TestHost_FullImages(t *testing.T) {
	dir := newDir(t)
	files := map[string]string{}
	for _, size := range []int64{512, 64 << 10, 1 << 20, 10<<20 + 512, 100 << 20, 700 << 20} {
		name := fmt.Sprintf("full-%d.raw", size)
		files[name] = filepath.Join(dir, name)
		f, err := os.Create(files[name])
		must.NoError(t, err)
		_, err = io.CopyN(f, rand.Reader, size)
		must.NoError(t, errors.Join(err, f.Close()))
	}
	// 300 MiB with a text that repeats, in a file of a few MiB.
	plain := filepath.Join(dir, "plain")
	must.NoError(t, os.WriteFile(plain, bytes.Repeat([]byte("sixteen letters\n"), 300<<20/16), 0o600))
	files["packed.qcow2"] = filepath.Join(dir, "packed.qcow2")
	command(t, "qemu-img", "convert", "-c", "-f", "raw", "-O", "qcow2", plain, files["packed.qcow2"])

	b := newBench(t, files)
	p := b.process()
	for name, file := range files {
		_, format, _ := strings.Cut(name, ".")
		v := &vmTask{AllocID: uuid.Generate(), URL: b.images.url + "/" + name, Digest: b.images.digests[name], Format: format,
			RootSize: "1GiB", Firmware: "bios", VCPUs: 1}
		p.must(&order{Do: "prepare", Task: v})
		made := b.base(name)
		info, err := os.Stat(made)
		must.NoError(t, err)
		t.Logf("%s: the disk of the cache has %d bytes", name, info.Size())
		must.StrContains(t, command(t, "qemu-img", "compare", "-f", format, "-F", "qcow2", file, made), "Images are identical")
		must.StrContains(t, command(t, "qemu-img", "check", made), "No errors")
	}
}

// A guest with cloud-init gets the environment and the files, and the user data wins.
func TestHost_CloudInit(t *testing.T) {
	b := newBench(t, map[string]string{"cloud.qcow2": needs(t, agentImageVariable)})
	p := b.process()
	// Without the second line, cloud-init of the Red Hat family takes the name in meta-data.
	v := b.cloud(`hostname: from-the-user
prefer_fqdn_over_hostname: false
write_files:
  - path: /etc/systemd/system/norca-env.service
    content: |
      [Service]
      Type=oneshot
      EnvironmentFile=/etc/norca/env
      ExecStart=/bin/sh -c "env -0 >/run/norca-env"
runcmd:
  - [sh, -c, "systemctl start norca-env.service >/run/norca-unit 2>&1; echo $? >>/run/norca-unit"]
`)
	v.setEnv(map[string][]byte{
		"WORD": []byte("two words, a 'quote' and a $dollar"), "LINES": []byte("one\ntwo"), "CONTROL": []byte("a\x01\r\x7fb"),
		"LONGEST": bytes.Repeat([]byte("x"), 128<<10-len("LONGEST=")-1),
		// With one of these, systemd would start nothing.
		"NOT_UTF8": []byte("a\xffb"), "NO_CHARACTER": []byte("\uffff"), "TOO_LONG": bytes.Repeat([]byte("x"), 128<<10),
		"a\\\nBAD=1": []byte("x"),
	})
	v.write(t, "local/greeting", "hello from the job\n")
	begin := time.Now()
	p.start(v)
	if strings.Contains(v.inCloud(t, "ls /usr/bin/qemu-ga /usr/sbin/qemu-ga /usr/libexec/qemu-ga 2>/dev/null || true"), "qemu-ga") {
		await(t, "the agent of the guest answers", guestTime, func() (bool, any) {
			_, err := p.do(&order{Do: "ready", StartID: v.StartID})
			return err == nil, err
		})
		t.Logf("ready after %v", time.Since(begin))
	} else {
		t.Log("the image has no guest agent, so this does not show when the VM is ready")
	}
	v.inCloud(t, "cloud-init status --wait >/dev/null; true")
	must.Eq(t, "from-the-user\n", v.inCloud(t, "hostname"))
	must.Eq(t, "hello from the job\n", v.inCloud(t, "cat /etc/norca/local/greeting"))
	must.StrContains(t, v.inCloud(t, ". /etc/norca/env; echo \"$WORD\"; echo \"$LINES\""), "two words, a 'quote' and a $dollar\none\ntwo\n")
	must.Eq(t, "# Norca left out: \"NOT_UTF8\", \"NO_CHARACTER\", \"TOO_LONG\", \"a\\\\\\nBAD=1\"\n", v.inCloud(t, "head -n 1 /etc/norca/env"))
	t.Logf("SELinux and the files:\n%s", v.inCloud(t, "getenforce 2>/dev/null; ls -laZ /etc/norca; cloud-init status --long; ausearch -m avc 2>/dev/null | tail -5"))
	// Both come from meta-data.
	id := strings.TrimSpace(v.inCloud(t, "cat /var/lib/cloud/data/instance-id"))
	seed, err := os.ReadFile(filepath.Join("/run/norca/vm", v.AllocID, string(v.id())+".seed"))
	must.NoError(t, err)
	must.StrContains(t, string(seed), `"instance-id":"`+id+`"`)
	must.StrContains(t, v.inCloud(t, "cloud-init query local_hostname"), "host-test-1")
	unit := v.inCloud(t, "cat /run/norca-unit; tr \"\\\\0\" \"\\\\n\" </run/norca-env 2>&1 | cut -c1-200; journalctl -u norca-env --no-pager | tail -5")
	t.Logf("the service with EnvironmentFile=:\n%q", unit)
	must.StrContains(t, unit, "WORD=two words, a 'quote' and a $dollar")
	must.StrContains(t, unit, "CONTROL=a\x01\r\x7fb")
	must.StrContains(t, unit, "LONGEST=xxx")
	for _, name := range []string{"NOT_UTF8", "NO_CHARACTER", "TOO_LONG", "BAD"} {
		must.StrNotContains(t, unit, name)
	}
}

// group returns the directory of the control group that systemd made for the VM.
func (v *vmTask) group(t testing.TB) string {
	t.Helper()
	line := command(t, "cat", fmt.Sprintf("/proc/%d/cgroup", qemuOf(t, v.AllocID)))
	group := filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(strings.TrimSpace(line), "0::"))
	for !strings.HasSuffix(group, ".scope") && len(group) > len("/sys/fs/cgroup") {
		group = filepath.Dir(group)
	}
	return group
}

// numbers reads a file of a control group that has a name and a number in each line.
func numbers(t testing.TB, file string) map[string]int64 {
	t.Helper()
	all := map[string]int64{}
	for _, line := range strings.Split(command(t, "cat", file), "\n") {
		if fields := strings.Fields(line); len(fields) == 2 {
			all[fields[0]], _ = strconv.ParseInt(fields[1], 10, 64)
		}
	}
	return all
}

// Two VMs that want all processors get them in the relation of their reservations.
func TestHost_WeightsUnderLoad(t *testing.T) {
	b := onlyCirros(t)
	p := b.process()
	small, large := b.task(), b.task()
	small.CPU, large.CPU = 500, 1500
	for _, v := range []*vmTask{small, large} {
		v.VCPUs = runtime.NumCPU()
		p.start(v)
		v.ssh(t, "true")
	}
	for _, v := range []*vmTask{small, large} {
		v.ssh(t, "for i in $(seq "+strconv.Itoa(v.VCPUs)+"); do nohup sh -c 'while :; do :; done' >/dev/null 2>&1 & done")
	}
	used := func(v *vmTask) int64 { return numbers(t, filepath.Join(v.group(t), "cpu.stat"))["usage_usec"] }
	time.Sleep(5 * time.Second) // both are at work now
	before, beforeLarge := used(small), used(large)
	time.Sleep(30 * time.Second)
	usedSmall, usedLarge := used(small)-before, used(large)-beforeLarge
	ratio := float64(usedLarge) / float64(usedSmall)
	t.Logf("in 30 s on %d processors: %d ms and %d ms, %.2f times as much", runtime.NumCPU(), usedSmall/1000, usedLarge/1000, ratio)
	must.Between(t, 2.2, ratio, 4)
}

// All that QEMU takes itself stays below what the formula keeps for it.
func TestHost_MemoryFormula(t *testing.T) {
	b := onlyCirros(t)
	p := b.process()
	for _, reserved := range []int64{256, 512, 1024, 2048} {
		v := b.task()
		v.MemoryMB = reserved
		p.start(v)
		// The guest writes all of its memory, and reads and writes its disk.
		v.ssh(t, `sudo sh -c 'mount -o remount,size=95% /dev/shm; dd if=/dev/zero of=/dev/shm/x bs=1M 2>/dev/null; rm /dev/shm/x
dd if=/dev/zero of=/fill bs=1M count=300 2>/dev/null; sync; dd if=/dev/vda of=/dev/null bs=1M 2>/dev/null; true'`)
		group := v.group(t)
		stat := numbers(t, filepath.Join(group, "memory.stat"))
		// libvirt sets the limit in a group of its own below that of systemd.
		limit, err := strconv.ParseInt(strings.TrimSpace(command(t, "cat", filepath.Join(group, "libvirt", "memory.max"))), 10, 64)
		must.NoError(t, err)
		must.Eq(t, (reserved+256)*virt.MiB, limit) // the reservation is no limit that ends a VM
		guest, err := virt.GuestBytes(reserved*virt.MiB, virt.GiB)
		must.NoError(t, err)
		used := stat["anon"] + stat["kernel"]
		t.Logf("reserved %4d MiB, guest %4d, anon %4d, kernel %3d, file %4d", reserved, guest/virt.MiB,
			stat["anon"]/virt.MiB, stat["kernel"]/virt.MiB, stat["file"]/virt.MiB)
		must.LessEq(t, reserved*virt.MiB, used)
		must.Greater(t, guest/2, used, must.Sprint("the guest did not take its memory, so this shows nothing"))
		p.end(v)
	}
}
