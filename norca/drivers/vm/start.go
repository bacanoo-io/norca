// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/libnetwork/resolvconf"
	"github.com/docker/docker/libnetwork/types"

	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/drivers/vm/seed"
	"github.com/bacanoo-io/norca/norca/drivers/vm/store"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/lib/cpuset"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

const (
	cardName = "main" // of the only card, also in the guest
	rootDisk = "root" // the serial of a disk is its name in the guest
	seedDisk = "seed"

	// limitExtra is how much more memory the whole VM can take than the task has reserved.
	limitExtra = 256 * virt.MiB

	// apiSocket is the socket of the task API, which is no file for a guest.
	apiSocket = "secrets/api.sock"
)

// PrepareImage loads the image of a task into the cache.
func (d *Driver) PrepareImage(ctx context.Context, r *drivers.ImageRequest) error {
	c, err := readJobConfig(r.Config)
	if err != nil {
		return structs.NewRecoverableError(err, false)
	}
	limited, cancel := context.WithTimeout(ctx, d.times.image)
	defer cancel()
	_, disks, err := d.awaitOpen(limited, d.allOpen)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	return disks.Image(ctx, &store.ImageRequest{
		Owner:    string(virt.NewVMID(r.AllocID, r.Task)),
		Digest:   c.ImageDigest,
		RootSize: c.RootSize,
		Pool:     c.Pool,
		Source:   r.Source,
		Progress: r.Progress,
	})
}

// start is one start of a task.
type start struct {
	d       *Driver
	cfg     *drivers.TaskConfig
	config  *vmConfig
	id      virt.VMID
	host    *Host
	disks   disks
	content *seed.Content
	spec    *virt.Spec
	begun   time.Time

	network  *virt.CardConfig
	card     *virt.Connection
	rootDisk store.RootDisk
}

// StartTask starts the VM of a task. All starts of a task have the same ID of the VM, and
// each has a new root disk, a new MAC and a new instance ID, so that the guest does its
// first start again.
func (d *Driver) StartTask(cfg *drivers.TaskConfig) (*drivers.TaskHandle, *drivers.DriverNetwork, error) {
	if _, err := d.taskOf(cfg.ID); err == nil {
		return nil, nil, fmt.Errorf("the task %s is started already", cfg.ID)
	}
	ctx, cancel := context.WithTimeout(d.ctx, d.times.image)
	defer cancel()
	host, disks, err := d.awaitOpen(ctx, d.allOpen)
	if err != nil {
		return nil, nil, err
	}
	s := &start{d: d, cfg: cfg.Copy(), id: virt.NewVMID(cfg.AllocID, cfg.Name), host: host, disks: disks}
	if err := s.prepare(); err != nil {
		return nil, nil, err
	}
	unlock, err := d.lock(ctx, s.id)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	handle, err := s.run()
	if err != nil {
		return nil, nil, retry(err)
	}
	return handle, nil, nil
}

// prepare finds all that is wrong with the task itself, before anything is changed. A new
// start would find the same, so these errors have no mark.
func (s *start) prepare() (err error) {
	if s.config, err = readTaskConfig(s.cfg); err != nil {
		return err
	}
	if s.network, err = s.cardConfig(); err != nil {
		return err
	}
	if s.content, err = s.seedContent(); err != nil {
		return err
	}
	return s.makeSpec()
}

func (s *start) run() (_ *drivers.TaskHandle, err error) {
	if err := s.do("remove-old", s.removeOld); err != nil {
		return nil, err // it is remembered, and nothing of this start is there
	}
	defer func() {
		if err == nil {
			return
		}
		s.d.releaseImage(s.id)
		r := &remain{id: s.id, allocID: s.cfg.AllocID, withDisk: true, cards: []*virt.Connection{s.lastCard()}}
		if left := s.d.takeAway(r); left != nil {
			s.d.log.Warn("something of a start that failed is left, trying again", "vm", s.id, "error", left)
		}
	}()
	var t *task
	for _, step := range []struct {
		name string
		do   func(ctx context.Context) error
	}{
		{"disk", s.makeDisk},
		{"network", s.connect},
		{"seed", s.writeSeed},
		{"define", s.define},
		{"start", s.startVM},
		{"return", func(context.Context) (err error) { t, err = s.task(); return err }},
	} {
		if err := s.do(step.name, step.do); err != nil {
			return nil, err
		}
	}
	handle := drivers.NewTaskHandle(handleVersion)
	handle.Config = s.cfg
	if err := handle.SetDriverState(&t.vm); err != nil {
		return nil, err
	}
	s.d.add(t)
	return handle, nil
}

func (s *start) do(name string, step func(ctx context.Context) error) error {
	if err := errors.Join(waitAt(s.d.ctx, name), s.d.step(name)); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(s.d.ctx, s.d.times.start)
	defer cancel()
	return step(ctx)
}

// removeOld takes away what an earlier start of the task left, also one that nobody ended.
func (s *start) removeOld(context.Context) error {
	r := &remain{id: s.id, allocID: s.cfg.AllocID, withDisk: true}
	s.d.mu.Lock()
	for _, t := range s.d.tasks {
		if t.vm.VMID == s.id {
			r.cards = append(r.cards, t.card)
			t.mu.Lock()
			t.replaced = true
			t.mu.Unlock()
			defer t.finish(virt.ReasonPowerOff)
		}
	}
	s.d.mu.Unlock()
	return s.d.takeAway(r)
}

func (s *start) makeDisk(ctx context.Context) (err error) {
	s.rootDisk, err = s.disks.NewRootDisk(ctx, string(s.id), s.config.ImageDigest, s.config.Pool, s.config.RootSize)
	if err != nil {
		return err
	}
	s.spec.Disks = []virt.Disk{
		{Name: rootDisk, Path: s.rootDisk.Path, Base: s.rootDisk.Base, Format: s.host.Disks.Name()},
		{Name: seedDisk, Path: seedPath(s.host, s.cfg.AllocID, s.id), Format: "raw", ReadOnly: true},
	}
	return nil
}

func (s *start) connect(ctx context.Context) (err error) {
	if s.card, err = s.host.Network.Connect(ctx, s.network); err != nil {
		return fmt.Errorf("the network card: %w", err)
	}
	s.spec.Cards = []virt.Card{s.card.Card}
	return nil
}

// lastCard is what takes the card away. Connect can also fail after it changed something.
func (s *start) lastCard() *virt.Connection {
	if s.card != nil {
		return s.card
	}
	return &virt.Connection{Card: virt.Card{Name: s.network.Name}, Config: *s.network}
}

// writeSeed writes the seed disk into the memory of the host. It has the secrets of the
// task, so nobody else can read it before the user of the VMs gets it.
func (s *start) writeSeed(context.Context) (err error) {
	s.content.Cards = []seed.CardConfig{{
		Name: cardName, MAC: s.card.Card.MAC, Primary: true, IPv6: s.card.IPv6, IPv6Gateway: s.card.IPv6Gateway,
	}}
	file, err := s.d.createIn(filepath.Split(seedPath(s.host, s.cfg.AllocID, s.id)))
	if err != nil {
		return err
	}
	err = seed.Write(file, s.content)
	if err == nil {
		s.d.mu.Lock()
		group := s.d.group
		s.d.mu.Unlock()
		err = giveToGroup(file, group)
	}
	s.content = nil // up to 16 MiB
	return errors.Join(err, file.Close())
}

func (s *start) define(ctx context.Context) error {
	if s.spec.Options == nil {
		known, err := s.host.Hypervisor.Capabilities(ctx)
		if err != nil {
			return err
		}
		if machines := known.Options["machine"]; len(machines) > 0 {
			s.spec.Options = map[string]string{"machine": machines[0]}
		}
	}
	return s.host.Hypervisor.Define(ctx, s.spec)
}

// startVM waits for its place, because VMs that start together hold up each other.
func (s *start) startVM(ctx context.Context) error {
	select {
	case s.d.starts <- struct{}{}:
	case <-ctx.Done():
		return errors.New("too many VMs start on this node now")
	}
	defer func() { <-s.d.starts }()
	s.begun = time.Now()
	if err := s.host.Hypervisor.Start(ctx, s.id); err != nil {
		return fmt.Errorf("the VM did not start: %w", err)
	}
	return nil
}

func (s *start) task() (*task, error) {
	card, err := json.Marshal(s.card)
	if err != nil {
		return nil, err
	}
	t := newTask(s.cfg, handleState{
		VMID: s.id, StartedAt: s.begun, Agent: s.config.Agent, Disk: s.rootDisk, ConsoleLog: s.config.ConsoleLog,
		Connection: card,
	}, s.card)
	t.cpu = &s.spec.CPU
	t.state = virt.State{Phase: virt.PhaseRunning}
	return t, nil
}

func (s *start) makeSpec() error {
	res := s.cfg.Resources
	if res == nil || res.NomadResources == nil {
		return errors.New("the task has no resources")
	}
	reserved := res.NomadResources.Memory.MemoryMB * virt.MiB
	guest, err := virt.GuestBytes(reserved, s.config.RootSize)
	if err != nil {
		return fmt.Errorf("resources.memory: %w", err)
	}
	vcpus := s.config.VCPUs
	if cores := len(res.NomadResources.Cpu.ReservedCores); cores > structs.MaxVMVCPUs {
		return fmt.Errorf("resources.cores can be at most %d with a VM", structs.MaxVMVCPUs)
	} else if cores > 0 {
		if vcpus != 0 && vcpus != cores {
			return errors.New("config.vcpus must be the number of resources.cores")
		}
		vcpus = cores
	}
	if vcpus == 0 {
		return errors.New("config.vcpus is missing")
	}
	s.d.mu.Lock()
	nodeID := s.d.config.NodeID
	s.d.mu.Unlock()
	cpu, _ := s.d.cpuOf(s.cfg) // if the shared cores are not known, follow sets them later
	s.spec = &virt.Spec{
		ID: s.id,
		Owner: virt.Owner{
			Cluster: s.cfg.Cluster, NodeID: nodeID, Namespace: s.cfg.Namespace, JobID: s.cfg.JobID,
			AllocID: s.cfg.AllocID, Task: s.cfg.Name, Start: s.cfg.ID,
		},
		VCPUs:       vcpus,
		CPU:         cpu,
		MemoryBytes: guest,
		LimitBytes:  reserved + limitExtra,
		Firmware:    virt.Firmware(s.config.Firmware),
		GuestAgent:  s.config.Agent,
	}
	if s.config.QEMUMachine != "" {
		s.spec.Options = map[string]string{"machine": s.config.QEMUMachine}
	}
	return nil
}

// cpuOf returns the share of a task in the cores of the host. The client changes the shared
// cores when tasks with cores of their own come and go. It writes them into the control group
// of the task, where no VM is, together with the cores of the task itself.
//
// isKnown is false if that cannot be read now. No shared cores would mean all of them.
func (d *Driver) cpuOf(cfg *drivers.TaskConfig) (cpu virt.CPU, isKnown bool) {
	cpu.Weight = virt.CPUWeightNormal
	if cfg.Resources == nil || cfg.Resources.NomadResources == nil {
		return cpu, true
	}
	for _, core := range cfg.Resources.NomadResources.Cpu.ReservedCores {
		cpu.Dedicated = append(cpu.Dedicated, int(core))
	}
	d.mu.Lock()
	total := int64(d.compute.TotalCompute)
	d.mu.Unlock()
	if mhz := cfg.Resources.NomadResources.Cpu.CpuShares; mhz > 0 && total > 0 {
		cpu.Weight = uint64(min(max(mhz*virt.CPUWeightMax/total, virt.CPUWeightMin), virt.CPUWeightMax))
	}
	if linux := cfg.Resources.LinuxResources; linux != nil && linux.CpusetCgroupPath != "" {
		text, err := os.ReadFile(filepath.Join(linux.CpusetCgroupPath, "cpuset.cpus"))
		if err != nil {
			return cpu, false
		}
		set, err := cpuset.Parse(strings.TrimSpace(string(text)))
		if err != nil || set.Size() == 0 {
			return cpu, false
		}
		for _, core := range set.ToSlice() {
			if !slices.Contains(cpu.Dedicated, int(core)) {
				cpu.Shared = append(cpu.Shared, int(core))
			}
		}
	}
	return cpu, true
}

func (s *start) cardConfig() (*virt.CardConfig, error) {
	isolation := s.cfg.NetworkIsolation
	if isolation == nil || isolation.Path == "" || isolation.NetworkStatus == nil {
		return nil, errors.New(`the allocation has no network of its own: a VM needs network.mode = "bridge" or "cni/<name>" in its group`)
	}
	status := isolation.NetworkStatus
	c := &virt.CardConfig{
		ID: s.id, Name: cardName, Mode: virt.CardTranslated,
		Network: isolation.Path, Interface: status.Interface,
		MAC: newMAC(), Hostname: hostname(s.cfg),
	}
	switch {
	case strings.HasPrefix(status.Mode, "cni/"):
		c.Mode = virt.CardDirect
	case status.Mode != "bridge":
		return nil, fmt.Errorf("a VM cannot have the network mode %q", status.Mode)
	}
	for _, text := range status.Addresses {
		addr, err := netip.ParseAddr(text)
		if err != nil {
			return nil, fmt.Errorf("the allocation has the address %q, which is none", text)
		}
		c.Addresses = append(c.Addresses, netip.PrefixFrom(addr.Unmap(), addr.Unmap().BitLen()))
	}

	servers, search := s.d.resolvers()
	if dns := s.cfg.DNS; dns != nil {
		if len(dns.Servers) > 0 {
			servers = dns.Servers
		}
		if len(dns.Searches) > 0 {
			search = dns.Searches
		}
	}
	for _, text := range servers {
		addr, err := netip.ParseAddr(text)
		if err != nil || addr.Zone() != "" {
			// It can be what a variable had in it, so it is not repeated.
			return nil, errors.New("network.dns: a server is not an address")
		}
		c.DNS = append(c.DNS, addr)
	}
	c.Search = slices.Clone(search)
	return c, nil
}

// hostResolvers returns the DNS of the host, as the tasks in containers get it. A resolver
// that listens only on the host itself is of no use for a guest, and the package knows where
// the others are then.
func hostResolvers() (servers, search []string) {
	file, err := resolvconf.Get()
	if err != nil {
		return nil, nil
	}
	return resolvconf.GetNameservers(file.Content, types.IP), resolvconf.GetSearchDomains(file.Content)
}

// newMAC returns a random address that no maker of cards has.
func newMAC() string {
	mac := make(net.HardwareAddr, 6)
	_, _ = rand.Read(mac) // never fails
	mac[0] = mac[0]&^1 | 2
	return mac.String()
}

var notInHostname = regexp.MustCompile(`[^a-z0-9]+`)

// hostname returns "<job>-<index of the allocation>" as a valid name.
func hostname(cfg *drivers.TaskConfig) string {
	const longest = 63
	end := ""
	if index, err := strconv.ParseUint(cfg.Env[taskenv.AllocIndex], 10, 32); err == nil {
		end = fmt.Sprintf("-%d", index)
	}
	name := cfg.JobName
	if name == "" {
		name = cfg.JobID
	}
	name = notInHostname.ReplaceAllString(strings.ToLower(name), "-")
	name = strings.Trim(name, "-")
	name = strings.TrimRight(name[:min(len(name), longest-len(end))], "-")
	if name == "" {
		name = "vm"
	}
	return name + end
}

// seedContent reads what the guest gets from the directory of the task.
func (s *start) seedContent() (*seed.Content, error) {
	files, err := seed.Collect(s.cfg.TaskDir().Dir, apiSocket)
	if err != nil {
		return nil, err
	}
	c := &seed.Content{InstanceID: uuid.Generate(), Hostname: s.network.Hostname, Files: files, Env: guestEnv(s.cfg.Env)}
	if s.config.UserData != "" {
		at := slices.IndexFunc(files, func(f seed.File) bool { return f.Path == s.config.UserData && !f.Mode.IsDir() })
		if at < 0 {
			return nil, errors.New("config.user_data: the task has no such file, or it is not a normal file")
		}
		// It is for cloud-init alone, and the files of the task do not have it a second time.
		c.UserData = files[at].Data
		c.Files = slices.Delete(files, at, at+1)
	}
	if err := errors.Join(seed.CheckUserData(c.UserData), seed.CheckEnv(c.Env)); err != nil {
		return nil, err
	}
	if left := seed.EnvLeftOut(c.Env); len(left) > 0 {
		s.d.tell(s.cfg, "The guest does not get these variables, because a shell or systemd cannot take them: "+firstNames(left))
	}
	return c, nil
}

// firstNames returns some of the names with quotes, for an event that stays small. A name can
// have any characters.
func firstNames(names []string) string {
	const most, longest = 10, 64
	var quoted []string
	for _, name := range names[:min(len(names), most)] {
		if len(name) > longest {
			name = name[:longest] + "..."
		}
		quoted = append(quoted, strconv.QuoteToASCII(name))
	}
	text := strings.Join(quoted, ", ")
	if more := len(names) - most; more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	return text
}

// guestEnv returns the environment of the task with the directories as they are in the
// guest, which has no directory of the allocation.
func guestEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for name, value := range env {
		switch name {
		case taskenv.AllocDir:
			continue
		case taskenv.TaskLocalDir:
			value = path.Join(seed.GuestDir, "local")
		case taskenv.SecretsDir:
			value = path.Join(seed.GuestDir, "secrets")
		}
		out[name] = value
	}
	return out
}
