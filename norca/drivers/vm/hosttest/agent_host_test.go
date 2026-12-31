// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux && vmhost

package hosttest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/shoenig/test/must"
	"golang.org/x/crypto/ssh"

	"github.com/bacanoo-io/norca/norca/api"
)

const (
	binaryVariable = "NORCA_VM_TEST_AGENT" // the program norca, built for this host
	cniVariable    = "NORCA_VM_TEST_CNI"   // the directory of the CNI plugins

	hostBridge = "nt19br0"
	hostSubnet = "172.31.219.0/24"
	hostSlice  = "nt19.slice" // another agent can use the usual one
	httpPort   = 14646
)

// node is one agent that is server and client at once, with the VM driver turned on. It is a
// process of its own, so that a test can kill it.
type node struct {
	t      testing.TB
	dir    string
	bin    string
	images *images
	api    *api.Client
	cmd    *exec.Cmd
	exited chan struct{}
	others map[string][]int // the VMs of Norca that were there before
}

// vms returns the VMs of this agent.
func (n *node) vms() map[string][]int {
	now := qemus()
	maps.DeleteFunc(now, func(id string, _ []int) bool { return n.others[id] != nil })
	return now
}

func newNode(t testing.TB) *node {
	n := &node{t: t, bin: needs(t, binaryVariable)}
	plugins := needs(t, cniVariable)
	image := needs(t, imageVariable)
	// Another agent would answer in place of the one of the test.
	for port := httpPort; port <= httpPort+4; port++ {
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		must.NoError(t, err, must.Sprint("the ports of the test are not free"))
		must.NoError(t, l.Close())
	}
	n.others = qemus()
	// The tables are there for good after the first network of an allocation.
	mustLeaveNothing(t, "rules table", "file /run/norca/vm/qemu", "file /run/norca/vm/network")
	// The bridge of the client stays for its next start, but not for that of the host.
	t.Cleanup(func() {
		_ = exec.Command("ip", "link", "del", hostBridge).Run()
		_ = exec.Command("iptables", "-D", "NOMAD-ADMIN", "-d", hostSubnet, "-o", hostBridge, "-j", "ACCEPT").Run()
	})
	t.Cleanup(func() {
		const slice = "/sys/fs/cgroup/" + hostSlice
		groups := []string{slice}
		entries, _ := os.ReadDir(slice)
		for _, e := range entries {
			if e.IsDir() {
				groups = append(groups, filepath.Join(slice, e.Name()))
			}
		}
		for _, group := range slices.Backward(groups) {
			if err := os.Remove(group); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a control group is still in use: %v", err)
			}
		}
	})
	n.dir = newDir(t)
	files := map[string]string{"cirros.qcow2": image}
	if with := os.Getenv(agentImageVariable); with != "" {
		files["cloud.qcow2"] = with
	}
	n.images = newImages(t, n.dir, files)
	must.NoError(t, os.Mkdir(filepath.Join(n.dir, "pool"), 0o711))
	n.file("agent.hcl", fmt.Sprintf(`
name      = "norca-t19"
data_dir  = %q
bind_addr = "127.0.0.1"
log_level = "DEBUG"

ports {
  http        = %d
  rpc         = %d
  serf        = %d
  bus         = %d
  bus_cluster = %d
}

advertise {
  http = "127.0.0.1"
  rpc  = "127.0.0.1"
  serf = "127.0.0.1"
}

server {
  enabled          = true
  bootstrap_expect = 1
}

client {
  enabled               = true
  servers               = ["127.0.0.1:%d"]
  cni_path              = %q
  bridge_network_name   = %q
  bridge_network_subnet = %q
  cgroup_parent         = %q

  options {
    "driver.allowlist"     = "vm"
    "fingerprint.denylist" = "env_aws,env_azure,env_digitalocean,env_gce"
  }
}

plugin "vm" {
  config {
    enabled = true
    pool "local" {
      path = %q
    }
  }
}
`, filepath.Join(n.dir, "data"), httpPort, httpPort+1, httpPort+2, httpPort+3, httpPort+4, httpPort+1, plugins, hostBridge, hostSubnet, hostSlice,
		filepath.Join(n.dir, "pool")))
	client, err := api.NewClient(&api.Config{Address: n.address()})
	must.NoError(t, err)
	n.api = client
	t.Cleanup(func() {
		if t.Failed() {
			n.showLog()
		}
		n.end(syscall.SIGINT)
		if dir := os.Getenv(logsVariable); dir != "" {
			command(t, "cp", n.logFile(), filepath.Join(dir, t.Name()+".log"))
		}
	})
	t.Cleanup(n.clean) // on its own, so that the agent ends also if this fails
	n.start()
	return n
}

func (n *node) address() string { return "http://127.0.0.1:" + strconv.Itoa(httpPort) }

func (n *node) logFile() string { return filepath.Join(n.dir, "agent.log") }

// showLog shows the warnings and errors of the agent, and its last lines.
func (n *node) showLog() {
	text, _ := os.ReadFile(n.logFile())
	lines := strings.Split(string(text), "\n")
	for i, line := range lines {
		if i > len(lines)-40 || strings.Contains(line, "[WARN]") || strings.Contains(line, "[ERROR]") {
			n.t.Log(line)
		}
	}
}

// start starts the agent, and waits until its node takes VMs.
func (n *node) start() {
	n.t.Helper()
	log, err := os.OpenFile(n.logFile(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	must.NoError(n.t, err)
	defer log.Close()
	cmd := exec.Command(n.bin, "agent", "-config", filepath.Join(n.dir, "agent.hcl"))
	cmd.Env = append(os.Environ(), "SSL_CERT_FILE="+n.images.ca)
	cmd.Stdout, cmd.Stderr = log, log
	must.NoError(n.t, cmd.Start())
	exited := make(chan struct{})
	n.cmd, n.exited = cmd, exited
	go func() { defer close(exited); _ = cmd.Wait() }()
	await(n.t, "the node takes VMs", 90*time.Second, func() (bool, any) {
		select {
		case <-exited:
			n.t.Fatal("the agent has ended")
		default:
		}
		nodes, _, err := n.api.Nodes().List(nil)
		if err != nil || len(nodes) != 1 {
			return false, err
		}
		vm := nodes[0].Drivers["vm"]
		return nodes[0].Status == "ready" && vm != nil && vm.Healthy, vm
	})
}

// clean takes all jobs away, also those that a failed test did not come to. Only an agent can
// do it: it knows the mounts, the networks and the control groups of its allocations.
func (n *node) clean() {
	if n.cmd == nil {
		n.start()
	}
	jobs, _, err := n.api.Jobs().List(nil)
	must.NoError(n.t, err)
	for _, job := range jobs {
		_, _, err := n.api.Jobs().Deregister(job.ID, true, nil)
		must.NoError(n.t, err)
	}
	await(n.t, "no allocation is left", guestTime, func() (bool, any) {
		if err := n.api.System().GarbageCollect(); err != nil {
			return false, err
		}
		left, err := os.ReadDir(filepath.Join(n.dir, "data", "alloc"))
		return err == nil && len(left) == 0 && len(n.vms()) == 0, fmt.Sprint(err, left, n.vms())
	})
}

func (n *node) end(signal syscall.Signal) {
	if n.cmd == nil {
		return
	}
	_ = n.cmd.Process.Signal(signal)
	select {
	case <-n.exited:
	case <-time.After(60 * time.Second):
		n.t.Errorf("the agent does not end after %v", signal)
		_ = n.cmd.Process.Kill()
		<-n.exited
	}
	n.cmd = nil
}

// run runs a command of norca, as a user does.
func (n *node) run(args ...string) (string, error) {
	cmd := exec.Command(n.bin, args...)
	cmd.Env = append(os.Environ(), "NORCA_ADDR="+n.address())
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (n *node) must(args ...string) string {
	n.t.Helper()
	out, err := n.run(args...)
	must.NoError(n.t, err, must.Sprintf("norca %q: %s", args, out))
	return out
}

func (n *node) refuses(want string, args ...string) {
	n.t.Helper()
	out, err := n.run(args...)
	must.Error(n.t, err, must.Sprintf("norca %q: %s", args, out))
	must.StrContains(n.t, out, want)
}

func (n *node) file(name, text string) string {
	path := filepath.Join(n.dir, name)
	must.NoError(n.t, os.WriteFile(path, []byte(text), 0o644))
	return path
}

// store writes the source of the images, with a list of blocked digests.
func (n *node) store(blocked ...string) string {
	n.t.Helper()
	list := map[string]any{}
	for file, digest := range n.images.digests {
		list[strings.TrimSuffix(file, ".qcow2")] = map[string]any{"url": n.images.url + "/" + file, "checksum": digest, "format": "qcow2"}
	}
	spec := map[string]any{"use": "images", "type": "https", "image": list}
	if len(blocked) > 0 {
		spec["blocked"] = blocked
	}
	text, err := json.Marshal(map[string]any{"Group": "vm.norca.io", "Kind": "VMStore", "Name": "tests", "Spec": spec})
	must.NoError(n.t, err)
	return n.must("object", "apply", n.file("store.json", string(text)))
}

type job struct {
	name, kind string
	image      string
	count      int
	memory     int
	config     string // more lines of the config of the task
	userData   string
	task       string // more lines of the task
	network    string
}

// cirros is a small VM that counts the seconds on its console and in a file.
func cirros(name string) job {
	return job{name: name, kind: "service", image: "tests/cirros", count: 1, memory: 320, network: "bridge",
		config: `root_size = "1GiB"
        firmware  = "bios"`,
		userData: `#!/bin/sh
(
  n=0
  while :; do
    n=$((n + 1))
    echo "$n" >/tmp/count.new && mv /tmp/count.new /tmp/count
    echo "count=$n" >/dev/ttyS0
    sleep 1
  done
) </dev/null >/dev/null 2>&1 &
`}
}

func (j job) hcl() string {
	return fmt.Sprintf(`job %q {
  type = %q

  group "g" {
    count = %d

    network {
      mode = %q
      port "ssh" {
        to = 22
      }
    }

    restart {
      attempts = 0
      mode     = "fail"
    }

    reschedule {
      attempts  = 0
      unlimited = false
    }

    task "vm" {
      driver       = "vm"
      kill_timeout = "30s"

      config {
        image     = %q
        vcpus     = 1
        user_data = "local/user-data"
        %s
      }

      template {
        destination = "local/user-data"
        data        = <<EOF
%sEOF
      }
%s
      resources {
        cpu    = 200
        memory = %d
      }
    }
  }
}
`, j.name, j.kind, j.count, j.network, j.image, j.config, j.userData, j.task, j.memory)
}

func (n *node) submit(j job) {
	n.t.Helper()
	n.must("job", "run", "-detach", n.file(j.name+".hcl", j.hcl()))
}

// allocs returns the allocations of a job that the servers want to run.
func (n *node) allocs(name string) []*api.Allocation {
	n.t.Helper()
	stubs, _, err := n.api.Jobs().Allocations(name, true, nil)
	must.NoError(n.t, err)
	var allocs []*api.Allocation
	for _, stub := range stubs {
		if stub.DesiredStatus == "run" {
			allocs = append(allocs, n.alloc(stub.ID))
		}
	}
	return allocs
}

func (n *node) alloc(id string) *api.Allocation {
	n.t.Helper()
	alloc, _, err := n.api.Allocations().Info(id, nil)
	must.NoError(n.t, err)
	return alloc
}

func events(alloc *api.Allocation) string {
	var text strings.Builder
	fmt.Fprintf(&text, "%s %s %s\n", alloc.ID, alloc.ClientStatus, alloc.ClientDescription)
	for name, task := range alloc.TaskStates {
		fmt.Fprintf(&text, "  %s is %s, failed %v\n", name, task.State, task.Failed)
		for _, e := range task.Events {
			fmt.Fprintf(&text, "    %s: %s\n", e.Type, e.DisplayMessage)
		}
	}
	return text.String()
}

// running waits until a job has count VMs of a version that run, each with one QEMU, and none
// of another version is left.
func (n *node) running(name string, version uint64, count int) []*api.Allocation {
	n.t.Helper()
	var allocs []*api.Allocation
	await(n.t, fmt.Sprintf("version %d of %s runs", version, name), guestTime, func() (bool, any) {
		allocs = n.allocs(name)
		var seen []string
		runs := 0
		for _, alloc := range allocs {
			if task := alloc.TaskStates["vm"]; *alloc.Job.Version == version && alloc.ClientStatus == "running" &&
				task != nil && task.State == "running" && qemuOf(n.t, alloc.ID) != 0 {
				runs++
			}
			seen = append(seen, events(alloc))
		}
		return runs == count && len(allocs) == count && len(n.vms()) == count, strings.Join(seen, "")
	})
	return allocs
}

// purge takes a job away with all that the client has of it.
func (n *node) purge(name string) {
	n.t.Helper()
	allocs := n.allocs(name)
	n.must("job", "stop", "-purge", "-detach", name)
	await(n.t, "the VMs are gone", 90*time.Second, func() (bool, any) {
		for _, alloc := range allocs {
			if pid := qemuOf(n.t, alloc.ID); pid != 0 {
				return false, alloc.ID
			}
		}
		return true, nil
	})
	must.NoError(n.t, n.api.System().GarbageCollect())
}

// sshTo returns the address of the port of the VM on this host.
func sshTo(t testing.TB, alloc *api.Allocation) string {
	t.Helper()
	for _, p := range alloc.AllocatedResources.Shared.Ports {
		if p.Label == "ssh" {
			return net.JoinHostPort(p.HostIP, strconv.Itoa(p.Value))
		}
	}
	t.Fatal("the allocation has no port for ssh")
	return ""
}

// sh runs a command in the guest, by its address or by the port of the host.
func sh(address, user, password, command string) (string, error) {
	conn, err := net.DialTimeout("tcp", address, 5*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(40 * time.Second)) // also for a guest that takes the connection and says nothing
	c, channels, requests, err := ssh.NewClientConn(conn, address, &ssh.ClientConfig{
		User: user, Auth: []ssh.AuthMethod{ssh.Password(password)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // each VM has a new key, and nothing secret goes there
	})
	if err != nil {
		return "", err
	}
	client := ssh.NewClient(c, channels, requests)
	defer client.Close()
	s, err := client.NewSession()
	if err != nil {
		return "", err
	}
	out, err := s.CombinedOutput(command)
	return string(out), err
}

// inCirros waits until the guest answers, which is when it has booted.
func inCirros(t testing.TB, alloc *api.Allocation, command string) string {
	t.Helper()
	var out string
	await(t, "the guest answers", guestTime, func() (bool, any) {
		var err error
		out, err = sh(sshTo(t, alloc), "cirros", "gocubsgo", command)
		return err == nil, fmt.Sprint(err, out)
	})
	return out
}

func count(t testing.TB, alloc *api.Allocation) int {
	t.Helper()
	n, err := strconv.Atoi(strings.TrimSpace(inCirros(t, alloc, "cat /tmp/count")))
	must.NoError(t, err)
	return n
}

// terminal is "norca vm console" in a terminal.
type terminal struct {
	t      testing.TB
	pty    *os.File
	cmd    *exec.Cmd
	exited chan error

	mu   sync.Mutex
	text bytes.Buffer
}

func (n *node) console(alloc *api.Allocation, args ...string) *terminal {
	n.t.Helper()
	c := &terminal{t: n.t, exited: make(chan error, 1),
		cmd: exec.Command(n.bin, slices.Concat([]string{"vm", "console"}, args, []string{alloc.ID})...)}
	c.cmd.Env = append(os.Environ(), "NORCA_ADDR="+n.address())
	var err error
	c.pty, err = pty.Start(c.cmd)
	must.NoError(n.t, err)
	n.t.Cleanup(func() { _ = c.cmd.Process.Kill() })
	go func() { c.exited <- c.cmd.Wait() }()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := c.pty.Read(buf)
			c.mu.Lock()
			c.text.Write(buf[:n])
			c.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return c
}

// until waits for a text that comes after what the last call has found.
func (c *terminal) until(text string) {
	c.t.Helper()
	await(c.t, fmt.Sprintf("%q on the console", text), guestTime, func() (bool, any) {
		c.mu.Lock()
		defer c.mu.Unlock()
		seen := c.text.String()
		_, after, isThere := strings.Cut(seen, text)
		if isThere {
			c.text.Reset()
			c.text.WriteString(after)
		}
		return isThere, seen
	})
}

func (c *terminal) say(text string) {
	c.t.Helper()
	_, err := io.WriteString(c.pty, text)
	must.NoError(c.t, err)
}

// leave presses the key that ends the session.
func (c *terminal) leave() {
	c.t.Helper()
	c.say("\x1d")
	select {
	case err := <-c.exited:
		must.NoError(c.t, err)
	case <-time.After(10 * time.Second):
		c.t.Error("the key does not end the console")
	}
	_ = c.pty.Close()
}

// The whole way of a user: an image, a job, the VM on the network and at the console, an agent
// that is killed, an update and the way back, a blocked image, and nothing is left.
func TestAgent(t *testing.T) {
	n := newNode(t)
	n.store()

	j := cirros("web")
	j.count = 2
	// A plan that changes something ends with 1.
	out, _ := n.run("job", "plan", n.file("plan.hcl", j.hcl()))
	must.StrContains(t, out, "All tasks successfully allocated")
	n.submit(j)
	allocs := n.running("web", 0, 2)
	must.Eq(t, 1, n.images.loaded("cirros.qcow2"), must.Sprint("two VMs of one image load it once"))
	for _, alloc := range allocs {
		out := inCirros(t, alloc, "ip -4 addr show dev eth0; ip route; cat /etc/resolv.conf; hostname")
		t.Logf("the guest %s:\n%s", alloc.Name, out)
		must.StrContains(t, out, "192.0.0.2/")
		must.StrContains(t, out, "default via 192.0.0.1")
	}

	// The console, with a real login.
	c := n.console(allocs[0])
	c.say("\r")
	c.until("login:")
	time.Sleep(time.Second)
	c.say("cirros\r")
	c.until("assword:")
	time.Sleep(time.Second)
	c.say("gocubsgo\r")
	c.until("$")
	c.say("echo sum-$((40+2))\r")
	c.until("sum-42")
	n.refuses("-take-over", "vm", "console", allocs[0].ID)
	c.say("exit\r")
	c.leave()
	await(t, "the log of the task has the console", 30*time.Second, func() (bool, any) {
		out, err := n.run("alloc", "logs", allocs[1].ID)
		return err == nil && strings.Contains(out, "count="), out
	})

	// The agent is killed, and the VMs go on.
	pids := []int{qemuOf(t, allocs[0].ID), qemuOf(t, allocs[1].ID)}
	before := count(t, allocs[0])
	n.end(syscall.SIGKILL)
	time.Sleep(5 * time.Second)
	n.start()
	n.running("web", 0, 2)
	must.Eq(t, pids, []int{qemuOf(t, allocs[0].ID), qemuOf(t, allocs[1].ID)})
	must.Greater(t, before+4, count(t, allocs[0]))
	must.StrContains(t, inCirros(t, allocs[0], askDHCP), "'192.0.0.2'")
	c = n.console(allocs[0])
	c.until("count=")
	c.leave()

	// A new version, and the way back.
	j.task = "\n      env {\n        COLOR = \"green\"\n      }\n"
	n.submit(j)
	n.running("web", 1, 2)
	n.must("job", "revert", "-detach", "web", "0")
	allocs = n.running("web", 2, 2)

	// The image is blocked: what runs goes on, and nothing new starts from it.
	out = n.store(n.images.digests["cirros.qcow2"])
	t.Logf("the answer to the list of blocked images: %s", out)
	must.StrContains(t, out, "2")
	other := n.file("other.hcl", cirros("other").hcl())
	n.refuses("is blocked", "job", "plan", other)
	n.refuses("is blocked", "job", "run", "-detach", other)
	n.refuses("is blocked", "job", "revert", "-detach", "web", "1")
	must.MapLen(t, 2, n.vms())
	n.must("alloc", "restart", allocs[0].ID)
	await(t, "the VM that starts again is refused", time.Minute, func() (bool, any) {
		seen := events(n.alloc(allocs[0].ID))
		return strings.Contains(seen, "is blocked") && qemuOf(t, allocs[0].ID) == 0, seen
	})
	must.Positive(t, qemuOf(t, allocs[1].ID))
	n.store()

	n.purge("web")
}

// A batch job ends with its guest. The end is known also when nobody was there to see it.
func TestAgent_Batch(t *testing.T) {
	n := newNode(t)
	n.store()
	var startDaemon func()
	for _, c := range []struct {
		name       string
		away, back func()
	}{
		{"nobody", func() {}, func() {}},
		{"agent", func() { n.end(syscall.SIGKILL) }, n.start},
		{"daemon", func() { startDaemon = stopLibvirt(t) }, func() { startDaemon() }},
		{"both", func() { n.end(syscall.SIGKILL); startDaemon = stopLibvirt(t) }, func() { startDaemon(); n.start() }},
	} {
		j := cirros("batch-" + c.name)
		j.kind = "batch"
		j.userData = "#!/bin/sh\n(sleep 25; echo work-is-done >/dev/ttyS0; poweroff) </dev/null >/dev/null 2>&1 &\n"
		n.submit(j)
		alloc := n.running(j.name, 0, 1)[0]
		inCirros(t, alloc, "true")
		c.away()
		time.Sleep(45 * time.Second)
		c.back()
		await(t, j.name+" ends", guestTime, func() (bool, any) {
			alloc = n.alloc(alloc.ID)
			return alloc.ClientStatus == "complete" || alloc.ClientStatus == "failed", events(alloc)
		})
		t.Logf("away was: %s\n%s", c.name, events(alloc))
		if alloc.ClientStatus != "complete" {
			t.Errorf("%s: the work of the guest was done, and the allocation is %s", j.name, alloc.ClientStatus)
		}
		n.purge(j.name)
	}
}

// The network of an allocation goes away with its VM, also when the servers refuse the next
// start of the task.
func TestAgent_RefusedRestart(t *testing.T) {
	n := newNode(t)
	for i := range 5 {
		n.store()
		name := fmt.Sprintf("refused-%d", i)
		n.submit(cirros(name))
		alloc := n.running(name, 0, 1)[0]
		n.store(n.images.digests["cirros.qcow2"])
		n.must("alloc", "restart", alloc.ID)
		await(t, "the VM that starts again is refused", time.Minute, func() (bool, any) {
			seen := events(n.alloc(alloc.ID))
			return strings.Contains(seen, "is blocked") && qemuOf(t, alloc.ID) == 0, seen
		})
		await(t, "the network of the allocation is gone", 10*time.Second, func() (bool, any) {
			_, err := os.Stat("/run/netns/" + alloc.ID)
			return errors.Is(err, fs.ErrNotExist), err
		})
		n.purge(name)
	}
}
