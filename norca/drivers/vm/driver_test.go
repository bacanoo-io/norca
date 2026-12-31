// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/client/lib/cpustats"
	"github.com/bacanoo-io/norca/norca/drivers/vm/store"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt/virttest"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// testDisks are pools in memory with real files for the root disks.
type testDisks struct {
	dir   string
	fail  func(call string) error // can be nil
	space []store.PoolSpace

	mu     sync.Mutex
	calls  []string
	images []store.ImageRequest
	holds  map[string]bool
	disks  map[string]string
	shared bool
	closed bool
}

func (s *testDisks) called(call string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)
	if s.fail != nil {
		return s.fail(call)
	}
	return nil
}

func (s *testDisks) Image(_ context.Context, r *store.ImageRequest) error {
	if err := s.called("Image"); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.images = append(s.images, *r)
	s.holds[r.Owner] = true
	return nil
}

func (s *testDisks) Release(owner string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.holds, owner)
}

func (s *testDisks) NewRootDisk(_ context.Context, owner, digest, pool string, size int64) (store.RootDisk, error) {
	if err := s.called("NewRootDisk"); err != nil {
		return store.RootDisk{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.disks[owner] != "" {
		return store.RootDisk{}, fmt.Errorf("%s has a root disk", owner)
	}
	path := filepath.Join(s.dir, owner+".qcow2")
	if err := os.WriteFile(path, fmt.Appendf(nil, "%s %s %d", digest, pool, size), 0o600); err != nil {
		return store.RootDisk{}, err
	}
	s.disks[owner] = path
	disk := store.RootDisk{Path: path}
	if s.shared {
		disk.Base = filepath.Join(s.dir, "base.qcow2")
	}
	return disk, nil
}

func (s *testDisks) RemoveRootDisk(owner string) error {
	if err := s.called("RemoveRootDisk"); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if path := s.disks[owner]; path != "" {
		delete(s.disks, owner)
		return os.Remove(path)
	}
	return nil
}

func (s *testDisks) Strays(known func(string) bool) (paths []string) {
	for _, owner := range s.owners() {
		if !known(owner) {
			paths = append(paths, owner)
		}
	}
	return paths
}

func (s *testDisks) owners() (all []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for owner := range s.disks {
		all = append(all, owner)
	}
	slices.Sort(all)
	return all
}

func (s *testDisks) Space() []store.PoolSpace {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.space)
}

func (s *testDisks) setSpace(space ...store.PoolSpace) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.space = space
}

func (s *testDisks) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

// textLog is a log that a test reads.
type textLog struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *textLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *textLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// host is a computer. It outlives the agents on it.
type host struct {
	*virttest.Fake
	net     *virttest.Network
	format  *virttest.Disks
	disks   *testDisks
	log     *textLog
	runDir  string
	allocs  string // the directory with the allocations
	cgroups string
	group   func(context.Context) (int, error)
	config  Config

	// What the agents get in place of Fake and net. Agents read them all the time, so a test
	// sets them before it starts one.
	hypervisor virt.Hypervisor
	network    virt.HostNetwork
}

func newHost(t *testing.T) *host {
	dir := t.TempDir()
	h := &host{
		Fake: virttest.New(), net: virttest.NewNetwork(), format: virttest.NewDisks(), log: &textLog{},
		disks:  &testDisks{dir: filepath.Join(dir, "pool"), holds: map[string]bool{}, disks: map[string]string{}},
		runDir: filepath.Join(dir, "run"), allocs: filepath.Join(dir, "allocs"), cgroups: filepath.Join(dir, "cgroups"),
		group:  func(context.Context) (int, error) { return -1, nil },
		config: Config{Enabled: true, Pools: map[string]PoolConfig{"local": {Path: "/pool"}}},
	}
	must.NoError(t, os.Mkdir(h.disks.dir, 0o700))
	h.disks.setSpace(store.PoolSpace{Name: "local", TotalBytes: 1000, FreeBytes: 500})
	h.hypervisor, h.network = h.Fake, h.net
	return h
}

// agent is a driver on a host, as an agent has it.
type agent struct {
	*Driver
	t    *testing.T
	host *host
	stop func() // ends the agent. The VMs go on

	mu     sync.Mutex
	events []string
}

// newAgent starts an agent. It has to be called in a bubble of synctest.
func newAgent(t *testing.T, h *host) *agent {
	ctx, cancel := context.WithCancel(t.Context())
	log := hclog.New(&hclog.LoggerOptions{Level: hclog.Trace, Output: h.log})
	a := &agent{t: t, host: h}
	a.Driver = New(ctx, log, func(*Config, hclog.Logger) (*Host, error) {
		return &Host{Hypervisor: h.hypervisor, Disks: h.format, Network: h.network, RunDir: h.runDir,
			Group: func(ctx context.Context) (int, error) { return h.group(ctx) }}, nil
	})
	a.openDisks = func(*Config, *Host, int, hclog.Logger) (disks, error) { return h.disks, nil }
	a.resolvers = func() ([]string, []string) { return []string{"192.0.2.53"}, []string{"example.com"} }
	a.stop = func() {
		cancel()
		a.work.Wait()
		synctest.Wait()
	}
	t.Cleanup(a.stop)

	config := &base.Config{AgentConfig: &base.AgentConfig{Driver: &base.ClientDriverConfig{
		NodeID: "node", StateDir: filepath.Join(h.runDir, "state"), Compute: cpustats.Compute{TotalCompute: 8000, NumCores: 4},
	}}}
	must.NoError(t, base.MsgPackEncode(&config.PluginConfig, &h.config))
	must.NoError(t, a.SetConfig(config))
	events, err := a.TaskEvents(ctx)
	must.NoError(t, err)
	go func() {
		for {
			select {
			case e := <-events:
				if e == nil {
					return
				}
				a.mu.Lock()
				a.events = append(a.events, e.Message)
				a.mu.Unlock()
			case <-ctx.Done():
				return
			}
		}
	}()
	synctest.Wait()
	return a
}

func (a *agent) told() []string {
	synctest.Wait()
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.events)
}

func bubble(t *testing.T, test func(t *testing.T, h *host)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) { test(t, newHost(t)) })
}

// newConfig returns the example of the design: a runner for CI with a port for SSH.
func newConfig(t *testing.T, h *host, change ...func(*drivers.TaskConfig, *TaskConfig)) *drivers.TaskConfig {
	allocID := uuid.Generate()
	cfg := &drivers.TaskConfig{
		ID: allocID + "/vm/1", AllocID: allocID, Name: "vm", JobID: "ci-runner", JobName: "ci-runner",
		Namespace: "prod", NodeID: "node", Cluster: "cluster",
		AllocDir: filepath.Join(h.allocs, allocID),
		Env:      map[string]string{"RUNNER_POOL": "small", "NORCA_ALLOC_INDEX": "2"},
		Resources: &drivers.Resources{
			NomadResources: &structs.AllocatedTaskResources{
				Cpu:    structs.AllocatedCpuResources{CpuShares: 1000},
				Memory: structs.AllocatedMemoryResources{MemoryMB: 4096},
			},
			LinuxResources: &drivers.LinuxResources{CpusetCgroupPath: filepath.Join(h.cgroups, allocID)},
		},
		NetworkIsolation: &drivers.NetworkIsolationSpec{
			Mode: drivers.NetIsolationModeGroup, Path: "/run/netns/" + allocID,
			NetworkStatus: &drivers.NetworkStatus{Mode: "bridge", Interface: "eth0", Addresses: []string{"172.26.64.9"}},
		},
	}
	for _, dir := range []string{"local", "secrets"} {
		must.NoError(t, os.MkdirAll(filepath.Join(cfg.TaskDir().Dir, dir), 0o755))
	}
	config := &TaskConfig{Image: "public/debian-13", ImageDigest: testDigest, RootSize: "20GiB", VCPUs: 2,
		Firmware: "uefi", Hypervisor: "qemu", Agent: true, ConsoleLog: true}
	for _, f := range change {
		f(cfg, config)
	}
	must.NoError(t, cfg.EncodeConcreteDriverConfig(config))
	return cfg
}

func vmOf(cfg *drivers.TaskConfig) virt.VMID { return virt.NewVMID(cfg.AllocID, cfg.Name) }

func (a *agent) start(cfg *drivers.TaskConfig) *drivers.TaskHandle {
	a.t.Helper()
	handle, _, err := a.StartTask(cfg)
	must.NoError(a.t, err)
	synctest.Wait()
	return handle
}

func (a *agent) wait(id string) <-chan *drivers.ExitResult {
	a.t.Helper()
	result, err := a.WaitTask(a.ctx, id)
	must.NoError(a.t, err)
	return result
}

// pass lets time go by, and then all that happens at that instant. After a sleep alone the
// driver may or may not have done what it does in that second.
func pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// mustRun fails if the task ends in the next minute.
func mustRun(t *testing.T, result <-chan *drivers.ExitResult) {
	t.Helper()
	pass(time.Minute)
	select {
	case r := <-result:
		t.Fatalf("the task ended with %v", r)
	default:
	}
}

func mustEnd(t *testing.T, result <-chan *drivers.ExitResult) *drivers.ExitResult {
	t.Helper()
	select {
	case r := <-result:
		synctest.Wait()
		return r
	case <-time.After(time.Minute):
		t.Fatal("the task did not end")
		return nil
	}
}

// mustBeClean fails if anything of a VM is left on the host.
func (h *host) mustBeClean(t *testing.T) {
	t.Helper()
	vms, err := h.List(t.Context())
	must.NoError(t, err)
	must.SliceEmpty(t, vms)
	must.SliceEmpty(t, h.net.Connections())
	must.SliceEmpty(t, h.disks.owners())
	must.MapEmpty(t, h.disks.holds)
	entries, err := os.ReadDir(h.runDir)
	must.NoError(t, err)
	must.SliceEmpty(t, entries)
}

var errTest = errors.New("the test says no")
