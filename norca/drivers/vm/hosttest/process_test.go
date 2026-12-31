// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux && vmhost

package hosttest

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/client/lib/cpustats"
	"github.com/bacanoo-io/norca/norca/drivers/vm"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// A test needs an agent that it can kill, and libvirt is one of the things that go on without
// it. So the test program starts itself once more, only with the driver, as the client has it.

const processVariable = "NORCA_VM_TEST_PROCESS"

func TestMain(m *testing.M) {
	if settings := os.Getenv(processVariable); settings != "" {
		if err := serveDriver([]byte(settings)); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

type settings struct{ NodeID, StateDir, Pool string }

// vmTask is a task with a VM, as a test writes it.
type vmTask struct {
	AllocID, StartID string
	URL, Digest      string
	Format           string // of the image
	RootSize         string
	Firmware         string
	Agent            bool
	VCPUs            int
	MemoryMB, CPU    int64
	Env              map[string][]byte // a value can be other than UTF-8
	AllocDir         string
	UserData         string // a path in the directory of the task
	Namespace, Mode  string // of the network
	Addresses        []string
}

type order struct {
	ID      int
	Do      string
	Task    *vmTask
	State   []byte
	StartID string
	Text    string
	Timeout time.Duration
}

type answer struct {
	ID    int
	Error string
	State []byte
	Text  string
	Exit  *drivers.ExitResult
}

func (v *vmTask) driverConfig() map[string]any {
	c := map[string]any{"image": "tests/image", "image_digest": v.Digest, "root_size": v.RootSize, "vcpus": v.VCPUs,
		"firmware": v.Firmware, "agent": v.Agent, "console_log": true}
	if v.UserData != "" {
		c["user_data"] = v.UserData
	}
	return c
}

func (v *vmTask) config(nodeID string) (*drivers.TaskConfig, error) {
	env := map[string]string{}
	for name, value := range v.Env {
		env[name] = string(value)
	}
	cfg := &drivers.TaskConfig{
		ID: v.StartID, AllocID: v.AllocID, Name: "vm", JobID: "host-test", JobName: "host-test", Namespace: "default",
		NodeID: nodeID, Cluster: "tests", AllocDir: v.AllocDir, Env: env,
		StdoutPath: filepath.Join(v.AllocDir, "stdout.fifo"),
		Resources: &drivers.Resources{NomadResources: &structs.AllocatedTaskResources{
			Cpu: structs.AllocatedCpuResources{CpuShares: v.CPU}, Memory: structs.AllocatedMemoryResources{MemoryMB: v.MemoryMB},
		}},
		NetworkIsolation: &drivers.NetworkIsolationSpec{Mode: drivers.NetIsolationModeGroup, Path: v.Namespace,
			NetworkStatus: &drivers.NetworkStatus{Mode: v.Mode, Interface: "eth0", Addresses: v.Addresses}},
	}
	return cfg, cfg.EncodeConcreteDriverConfig(v.driverConfig())
}

// serveDriver is the process with the driver. It ends with its standard input.
func serveDriver(text []byte) error {
	var with settings
	if err := json.Unmarshal(text, &with); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := hclog.New(&hclog.LoggerOptions{Level: hclog.Debug, Output: os.Stderr})
	d := vm.PluginConfig.Factory(ctx, log).(*vm.Driver)
	config := &base.Config{AgentConfig: &base.AgentConfig{Driver: &base.ClientDriverConfig{
		NodeID: with.NodeID, StateDir: with.StateDir, Compute: cpustats.Compute{TotalCompute: 8000, NumCores: 4},
	}}}
	err := base.MsgPackEncode(&config.PluginConfig, &vm.Config{Enabled: true,
		Pools:      map[string]vm.PoolConfig{"local": {Path: with.Pool, Reserved: "1%", Overcommit: 4}},
		ImageCache: vm.CacheConfig{MaxSize: "10GiB"}})
	if err == nil {
		err = d.SetConfig(config)
	}
	if err != nil {
		return err
	}
	s := &driverProcess{d: d, with: with, consoles: map[string]drivers.Console{}}
	var writing sync.Mutex
	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return nil
		}
		var o order
		if err := json.Unmarshal(line, &o); err != nil {
			return err
		}
		go func() {
			a := s.answer(ctx, &o)
			a.ID = o.ID
			text, _ := json.Marshal(a)
			writing.Lock()
			defer writing.Unlock()
			fmt.Fprintf(os.Stdout, "%s\n", text)
		}()
	}
}

type driverProcess struct {
	d    *vm.Driver
	with settings

	mu       sync.Mutex
	consoles map[string]drivers.Console
}

func (s *driverProcess) answer(ctx context.Context, o *order) *answer {
	a, err := s.do(ctx, o)
	if a == nil {
		a = &answer{}
	}
	if err != nil {
		a.Error = err.Error()
	}
	return a
}

func (s *driverProcess) do(ctx context.Context, o *order) (*answer, error) {
	limited, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	switch o.Do {
	case "healthy":
		prints, err := s.d.Fingerprint(limited)
		if err != nil {
			return nil, err
		}
		last := "nothing"
		for p := range prints {
			if last = p.HealthDescription; p.Health == drivers.HealthStateHealthy {
				return &answer{Text: last}, nil
			}
		}
		return nil, errors.New("the driver is not healthy: " + last)
	case "start", "prepare":
		err := s.d.PrepareImage(limited, &drivers.ImageRequest{AllocID: o.Task.AllocID, Task: "vm", Config: o.Task.driverConfig(),
			Source: func(context.Context) (*structs.VMImageSource, error) {
				return &structs.VMImageSource{Name: "tests/image", Digest: o.Task.Digest, URL: o.Task.URL, Format: o.Task.Format}, nil
			}, Progress: func(string) {}})
		if err != nil || o.Do == "prepare" {
			return nil, err
		}
		cfg, err := o.Task.config(s.with.NodeID)
		if err != nil {
			return nil, err
		}
		handle, _, err := s.d.StartTask(cfg)
		if err != nil {
			return nil, err
		}
		return &answer{State: handle.DriverState}, nil
	case "recover":
		cfg, err := o.Task.config(s.with.NodeID)
		if err != nil {
			return nil, err
		}
		handle := drivers.NewTaskHandle(1)
		handle.Config, handle.DriverState = cfg, o.State
		return nil, s.d.RecoverTask(handle)
	case "stop":
		return nil, s.d.StopTask(o.StartID, o.Timeout, "")
	case "leftover":
		// The client has only the time of the start, which was lost before StartTask returned.
		found, err := s.d.StopLeftover(limited, &drivers.TaskStart{AllocID: o.Task.AllocID, Name: "vm"}, 10*time.Second, "")
		return &answer{Text: fmt.Sprint(found)}, err
	case "vms":
		vms, err := s.d.NodeVMs(limited)
		return &answer{Text: fmt.Sprint(len(vms))}, err
	case "destroy":
		return nil, s.d.DestroyTask(o.StartID, true)
	case "ready":
		_, err := s.d.TaskReady(o.StartID)
		return nil, err
	case "status":
		status, err := s.d.InspectTask(o.StartID)
		if err != nil {
			return nil, err
		}
		return &answer{Text: string(status.State)}, nil
	case "wait":
		result, err := s.d.WaitTask(limited, o.StartID)
		if err != nil {
			return nil, err
		}
		return &answer{Exit: <-result}, nil
	case "console":
		c, err := s.d.OpenConsole(limited, o.StartID, true)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.consoles[o.StartID] = c
		s.mu.Unlock()
		return nil, nil
	case "read", "write":
		s.mu.Lock()
		c := s.consoles[o.StartID]
		s.mu.Unlock()
		if c == nil {
			return nil, errors.New("the console is not open")
		}
		if o.Do == "write" {
			_, err := io.WriteString(c, o.Text)
			return nil, err
		}
		buf := make([]byte, 32*1024)
		n, err := c.Read(buf)
		return &answer{Text: string(buf[:n])}, err
	}
	return nil, fmt.Errorf("unknown order %q", o.Do)
}

// process is that process, as the test sees it.
type process struct {
	t    testing.TB
	with settings
	log  string
	cmd  *exec.Cmd
	in   io.WriteCloser

	mu      sync.Mutex
	next    int
	waiting map[int]chan *answer
	gone    chan struct{}
}

func newProcess(t testing.TB, with settings, env ...string) *process {
	t.Helper()
	text, err := json.Marshal(with)
	must.NoError(t, err)
	p := &process{t: t, with: with, log: filepath.Join(filepath.Dir(with.StateDir), "driver.log"),
		waiting: map[int]chan *answer{}, gone: make(chan struct{})}
	log, err := os.OpenFile(p.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	must.NoError(t, err)
	defer log.Close()
	p.cmd = exec.Command(os.Args[0])
	p.cmd.Env = append(append(os.Environ(), processVariable+"="+string(text)), env...)
	p.cmd.Stderr = log
	p.in, err = p.cmd.StdinPipe()
	must.NoError(t, err)
	out, err := p.cmd.StdoutPipe()
	must.NoError(t, err)
	must.NoError(t, p.cmd.Start())
	go func() {
		defer close(p.gone)
		for in := bufio.NewReader(out); ; {
			line, err := in.ReadBytes('\n')
			if err != nil {
				_ = p.cmd.Wait()
				return
			}
			var a answer
			if json.Unmarshal(line, &a) != nil {
				continue
			}
			p.mu.Lock()
			w := p.waiting[a.ID]
			delete(p.waiting, a.ID)
			p.mu.Unlock()
			if w != nil {
				w <- &a
			}
		}
	}()
	t.Cleanup(p.kill)
	return p
}

func (p *process) kill() {
	_ = p.cmd.Process.Signal(syscall.SIGKILL)
	<-p.gone
}

// ask gives an order. The answer comes later, and never if the process ends.
func (p *process) ask(o *order) <-chan *answer {
	if o.Timeout == 0 {
		o.Timeout = 3 * time.Minute
	}
	w := make(chan *answer, 1)
	p.mu.Lock()
	p.next++
	o.ID = p.next
	p.waiting[o.ID] = w
	p.mu.Unlock()
	text, err := json.Marshal(o)
	must.NoError(p.t, err)
	_, _ = p.in.Write(append(text, '\n'))
	return w
}

func (p *process) do(o *order) (*answer, error) {
	select {
	case a := <-p.ask(o):
		if a.Error != "" {
			return a, errors.New(a.Error)
		}
		return a, nil
	case <-p.gone:
		return &answer{}, errors.New("the process of the driver has ended")
	case <-time.After(5 * time.Minute):
		return &answer{}, fmt.Errorf("no answer to %q", o.Do)
	}
}

func (p *process) must(o *order) *answer {
	p.t.Helper()
	a, err := p.do(o)
	must.NoError(p.t, err, must.Sprint(o.Do))
	return a
}
