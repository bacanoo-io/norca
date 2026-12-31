// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux && vmhost

package hosttest

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
)

const (
	benchBridge  = "nt19br1"
	benchGateway = "172.31.218.1"
	benchNet     = "172.31.218."
	benchNet6    = "fd19:218::"

	// askDHCP asks the DHCP server in cirros, and changes nothing there.
	askDHCP = "sudo dhcpcd -4 -T --nodelay -t 1 eth0 2>&1 | grep new_ip_address="
)

// bench is a host for the driver alone: a pool, images, and a network where each allocation
// has a namespace with an address, as the client makes it.
type bench struct {
	t      testing.TB
	dir    string
	images *images
	with   settings
	allocs int
}

func newBench(t testing.TB, images map[string]string) *bench {
	mustLeaveNothing(t, "rules table", "file /run/norca/vm/qemu", "file /run/norca/vm/network")
	b := &bench{t: t, dir: newDir(t)}
	b.images = newImages(t, b.dir, images)
	b.with = settings{NodeID: hostPrefix + uuid.Generate(), StateDir: filepath.Join(b.dir, "state"), Pool: filepath.Join(b.dir, "pool")}
	for _, dir := range []string{b.with.StateDir, b.with.Pool} {
		must.NoError(t, os.Mkdir(dir, 0o711))
	}
	command(t, "ip", "link", "add", benchBridge, "type", "bridge")
	t.Cleanup(func() { command(t, "ip", "link", "del", benchBridge) })
	command(t, "ip", "addr", "add", benchGateway+"/24", "dev", benchBridge)
	command(t, "ip", "-6", "addr", "add", benchNet6+"1/64", "dev", benchBridge, "nodad")
	command(t, "ip", "link", "set", benchBridge, "up")
	return b
}

// onlyCirros is a bench with the image of cirros.
func onlyCirros(t testing.TB) *bench {
	return newBench(t, map[string]string{"cirros.qcow2": needs(t, imageVariable)})
}

// process starts the driver, and waits until it takes VMs.
func (b *bench) process(env ...string) *process {
	b.t.Helper()
	p := newProcess(b.t, b.with, append(env, "SSL_CERT_FILE="+b.images.ca)...)
	b.t.Cleanup(func() {
		if dir := os.Getenv(logsVariable); dir != "" {
			command(b.t, "cp", p.log, filepath.Join(dir, b.t.Name()+".log"))
		}
		if b.t.Failed() {
			text, _ := os.ReadFile(p.log)
			lines := strings.Split(string(text), "\n")
			b.t.Logf("the end of the log of the driver:\n%s", strings.Join(lines[max(0, len(lines)-30):], "\n"))
		}
	})
	p.must(&order{Do: "healthy", Timeout: time.Minute})
	return p
}

// task returns a small VM with a network of its own.
func (b *bench) task() *vmTask {
	b.t.Helper()
	b.allocs++
	v := &vmTask{AllocID: uuid.Generate(), Format: "qcow2", RootSize: "1GiB", Firmware: "bios", VCPUs: 1, CPU: 500, MemoryMB: 320, Mode: "bridge",
		URL: b.images.url + "/cirros.qcow2", Digest: b.images.digests["cirros.qcow2"],
		Env: map[string][]byte{"NORCA_ALLOC_INDEX": []byte(strconv.Itoa(b.allocs))}}
	v.again()
	name := hostPrefix + strconv.Itoa(b.allocs)
	command(b.t, "ip", "netns", "add", name)
	b.t.Cleanup(func() { command(b.t, "ip", "netns", "del", name) })
	veth := "nt19v" + strconv.Itoa(b.allocs)
	command(b.t, "ip", "link", "add", veth, "type", "veth", "peer", "name", "eth0", "netns", name)
	command(b.t, "ip", "link", "set", veth, "master", benchBridge, "up")
	inside := func(args ...string) { command(b.t, "ip", append([]string{"-n", name}, args...)...) }
	address := benchNet + strconv.Itoa(10+b.allocs)
	inside("addr", "add", address+"/24", "dev", "eth0")
	inside("link", "set", "lo", "up")
	inside("link", "set", "eth0", "up")
	inside("route", "add", "default", "via", benchGateway)
	v.Namespace, v.Addresses = "/run/netns/"+name, []string{address}
	v.AllocDir = filepath.Join(b.dir, "allocs", v.AllocID)
	for _, dir := range []string{"local", "secrets", "tmp"} {
		must.NoError(b.t, os.MkdirAll(filepath.Join(v.AllocDir, "vm", dir), 0o755))
	}
	return v
}

// again gives the task the ID of its next start.
func (v *vmTask) again() { v.StartID = v.AllocID + "/vm/" + uuid.Short() }

func (v *vmTask) id() virt.VMID { return virt.NewVMID(v.AllocID, "vm") }

func (v *vmTask) address(port int) string { return v.Addresses[0] + ":" + strconv.Itoa(port) }

func (v *vmTask) write(t testing.TB, name, text string) {
	t.Helper()
	must.NoError(t, os.WriteFile(filepath.Join(v.AllocDir, "vm", name), []byte(text), 0o644))
}

// ssh runs a command in cirros. It waits until the guest answers.
func (v *vmTask) ssh(t testing.TB, script string) string {
	t.Helper()
	var out string
	await(t, "the guest answers", 2*time.Minute, func() (bool, any) {
		var err error
		out, err = sh(v.address(22), "cirros", "gocubsgo", script)
		return err == nil, fmt.Sprint(err, " ", out)
	})
	return out
}

// start starts a VM that is gone at the end of the test.
func (p *process) start(v *vmTask) []byte {
	p.t.Helper()
	a := p.must(&order{Do: "start", Task: v})
	p.t.Cleanup(func() {
		select {
		case <-p.gone:
			return // the next process has it
		default:
			p.end(v)
		}
	})
	return a.State
}

func (p *process) recover(v *vmTask, state []byte) {
	p.t.Helper()
	p.must(&order{Do: "recover", Task: v, State: state})
	p.t.Cleanup(func() {
		select {
		case <-p.gone:
		default:
			p.end(v)
		}
	})
}

// end takes the VM away, also if it has gone before.
func (p *process) end(v *vmTask) {
	p.t.Helper()
	await(p.t, "the VM is taken away", 2*time.Minute, func() (bool, any) {
		_, err := p.do(&order{Do: "destroy", StartID: v.StartID})
		return err == nil || strings.Contains(err.Error(), "task not found"), err
	})
	must.Zero(p.t, qemuOf(p.t, v.AllocID))
}

// driverConsole is the console of a VM, by the driver.
type driverConsole struct {
	p    *process
	v    *vmTask
	seen string
}

func (p *process) console(v *vmTask) *driverConsole {
	p.t.Helper()
	await(p.t, "the console opens", 30*time.Second, func() (bool, any) {
		_, err := p.do(&order{Do: "console", StartID: v.StartID})
		return err == nil, err
	})
	return &driverConsole{p: p, v: v}
}

func (c *driverConsole) until(text string) {
	c.p.t.Helper()
	for end := time.Now().Add(3 * time.Minute); ; {
		if _, after, ok := strings.Cut(c.seen, text); ok {
			c.seen = after
			return
		}
		if time.Now().After(end) {
			c.p.t.Fatalf("%q did not come. Seen: %s", text, c.seen)
		}
		a, err := c.p.do(&order{Do: "read", StartID: c.v.StartID})
		c.seen += a.Text
		must.NoError(c.p.t, err, must.Sprintf("%q did not come. Seen: %s", text, c.seen))
	}
}

func (c *driverConsole) say(text string) {
	c.p.t.Helper()
	c.p.must(&order{Do: "write", StartID: c.v.StartID, Text: text})
}

// cloud returns a VM of a cloud image, with a user "tester", and the script in its user data.
func (b *bench) cloud(more string) *vmTask {
	v := b.task()
	v.URL, v.Digest = b.images.url+"/cloud.qcow2", b.images.digests["cloud.qcow2"]
	v.RootSize, v.Firmware, v.MemoryMB, v.VCPUs, v.Agent = "12GiB", "uefi", 1400, 2, true
	v.UserData = "local/user-data"
	v.write(b.t, v.UserData, `#cloud-config
users:
  - name: tester
    plain_text_passwd: tester
    lock_passwd: false
    sudo: "ALL=(ALL) NOPASSWD:ALL"
ssh_pwauth: true
`+more)
	return v
}

func (v *vmTask) inCloud(t testing.TB, script string) string {
	t.Helper()
	var out string
	await(t, "the guest answers", 4*time.Minute, func() (bool, any) {
		var err error
		out, err = sh(v.address(22), "tester", "tester", "sudo sh -c '"+script+"'")
		return err == nil, fmt.Sprint(err, " ", out)
	})
	return out
}

func (v *vmTask) setEnv(values map[string][]byte) { maps.Copy(v.Env, values) }
