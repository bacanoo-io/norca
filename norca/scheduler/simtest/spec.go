// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The specs describe a cluster in plain values. The generator makes them, a
// failing run is cut down by making them smaller, and a finding is stored as
// the JSON of them. A zero value means "not set" everywhere, so that dropping a
// field gives a simpler case.

// ClusterSpec is what a run starts with. The nodes and jobs come with the
// events.
type ClusterSpec struct {
	// Algorithm is "binpack" (default) or "spread".
	Algorithm string `json:",omitempty"`

	// Preemption turns preemption on for service and batch jobs. It is
	// always on for system jobs, as in a new cluster.
	Preemption bool `json:",omitempty"`

	// Quota limits the namespace QuotaNamespace, nil for none.
	Quota *QuotaSpec `json:",omitempty"`
}

// QuotaNamespace is the namespace with the quota of the cluster.
const QuotaNamespace = "limited"

const quotaName = "limit"

// QuotaSpec is a quota; 0 is unlimited.
type QuotaSpec struct {
	CPU         int `json:",omitempty"`
	MemoryMB    int `json:",omitempty"`
	Allocations int `json:",omitempty"`
}

// Build returns the quota for the region of the simulation.
func (q QuotaSpec) Build() *structs.QuotaSpec {
	limit := &structs.QuotaLimit{Region: Region, RegionLimit: &structs.Resources{CPU: q.CPU, MemoryMB: q.MemoryMB}}
	if q.Allocations != 0 {
		limit.Allocations = pointer.Of(q.Allocations)
	}
	spec := &structs.QuotaSpec{Name: quotaName, Limits: []*structs.QuotaLimit{limit}}
	spec.Canonicalize()
	spec.SetHash()
	return spec
}

// NodeSpec is a node.
type NodeSpec struct {
	Name  string
	DC    string
	Pool  string            `json:",omitempty"`
	Class string            `json:",omitempty"`
	Attr  map[string]string `json:",omitempty"`
	Meta  map[string]string `json:",omitempty"`

	CPU      int
	Cores    int `json:",omitempty"`
	MemoryMB int
	DiskMB   int

	ReservedCPU      int    `json:",omitempty"`
	ReservedMemoryMB int    `json:",omitempty"`
	ReservedDiskMB   int    `json:",omitempty"`
	ReservedPorts    string `json:",omitempty"`

	MinDynamicPort int `json:",omitempty"`
	MaxDynamicPort int `json:",omitempty"`

	Devices []DeviceSpec `json:",omitempty"`
}

// DeviceSpec is a device model with its number of instances.
type DeviceSpec struct {
	Vendor, Type, Name string
	Count              int
}

// ID returns an ID that depends on the words alone, in the form of a UUID.
// The scheduler takes its shuffle from the last eight characters of the ID of
// an evaluation, so these IDs also fix the order of the nodes.
func ID(words ...any) string {
	sum := sha256.Sum256([]byte(fmt.Sprintln(words...)))
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

// ID returns the ID of the node, which depends on its name alone.
func (s NodeSpec) ID() string { return ID("node", s.Name) }

// Build returns the node, ready and eligible.
func (s NodeSpec) Build() *structs.Node {
	const address = "192.168.0.100"
	n := &structs.Node{
		ID:         s.ID(),
		SecretID:   ID("secret", s.Name),
		Name:       s.Name,
		Datacenter: s.DC,
		NodePool:   s.Pool,
		NodeClass:  s.Class,
		Attributes: map[string]string{"kernel.name": "linux", "driver.exec": "1"},
		Meta:       maps.Clone(s.Meta),
		Drivers:    map[string]*structs.DriverInfo{"exec": {Detected: true, Healthy: true}},
		NodeResources: &structs.NodeResources{
			Cpu:    structs.NodeCpuResources{CpuShares: int64(s.CPU), TotalCpuCores: uint16(s.Cores)},
			Memory: structs.NodeMemoryResources{MemoryMB: int64(s.MemoryMB)},
			Disk:   structs.NodeDiskResources{DiskMB: int64(s.DiskMB)},
			Networks: []*structs.NetworkResource{
				{Mode: "host", Device: "eth0", CIDR: address + "/32", IP: address, MBits: 1000},
				// As every client with the bridge module reports it
				{Mode: "bridge"},
			},
			NodeNetworks: []*structs.NodeNetworkResource{{
				Mode: "host", Device: "eth0", Speed: 1000,
				Addresses: []structs.NodeNetworkAddress{
					{Alias: "default", Address: address, Family: structs.NodeNetworkAF_IPv4},
				},
			}},
			MinDynamicPort: s.MinDynamicPort,
			MaxDynamicPort: s.MaxDynamicPort,
		},
		ReservedResources: &structs.NodeReservedResources{
			Cpu:      structs.NodeReservedCpuResources{CpuShares: int64(s.ReservedCPU)},
			Memory:   structs.NodeReservedMemoryResources{MemoryMB: int64(s.ReservedMemoryMB)},
			Disk:     structs.NodeReservedDiskResources{DiskMB: int64(s.ReservedDiskMB)},
			Networks: structs.NodeReservedNetworkResources{ReservedHostPorts: s.ReservedPorts},
		},
		Status:                structs.NodeStatusReady,
		SchedulingEligibility: structs.NodeSchedulingEligible,
	}
	maps.Copy(n.Attributes, s.Attr)
	for i := range s.Cores {
		n.NodeResources.Cpu.ReservableCpuCores = append(n.NodeResources.Cpu.ReservableCpuCores, uint16(i))
	}
	for _, d := range s.Devices {
		dev := &structs.NodeDeviceResource{Vendor: d.Vendor, Type: d.Type, Name: d.Name}
		for i := range d.Count {
			dev.Instances = append(dev.Instances, &structs.NodeDevice{ID: ID("device", s.Name, d.Name, i), Healthy: true})
		}
		n.NodeResources.Devices = append(n.NodeResources.Devices, dev)
	}
	n.Canonicalize()
	if err := n.ComputeClass(); err != nil {
		panic(err)
	}
	return n
}

// ConstraintSpec is a constraint, for the distinct_* operands too.
type ConstraintSpec struct {
	L  string `json:",omitempty"`
	Op string
	R  string `json:",omitempty"`
}

// AffinitySpec is an affinity.
type AffinitySpec struct {
	L, Op, R string
	Weight   int
}

// SpreadSpec is a spread. Without targets it is an even spread.
type SpreadSpec struct {
	Attribute string
	Weight    int
	Targets   []SpreadTargetSpec `json:",omitempty"`
}

// SpreadTargetSpec is a target of a spread.
type SpreadTargetSpec struct {
	Value   string
	Percent int
}

// RuleSpec is a separate or colocate rule. A Weight of 0 makes it required.
type RuleSpec struct {
	App    string
	Scope  string `json:",omitempty"`
	Weight int    `json:",omitempty"`
}

// RequestSpec is a request for devices.
type RequestSpec struct {
	Name  string
	Count int
}

// TaskSpec is a task.
type TaskSpec struct {
	Name     string
	Hook     string `json:",omitempty"`
	Sidecar  bool   `json:",omitempty"`
	CPU      int
	Cores    int `json:",omitempty"`
	MemoryMB int
	Devices  []RequestSpec `json:",omitempty"`

	// ExitDone is kill_exit_done, and Kill kill_timeout.
	ExitDone bool          `json:",omitempty"`
	Kill     time.Duration `json:",omitempty"`
}

// UpdateSpec is the update block of a service job. The rest of the block has
// short, fixed times.
type UpdateSpec struct {
	MaxParallel int
	Canary      int `json:",omitempty"`
}

// RescheduleSpec is the reschedule block. A zero Attempts means unlimited.
type RescheduleSpec struct {
	Attempts int `json:",omitempty"`
	Delay    time.Duration
	Function string

	// Off disables rescheduling.
	Off bool `json:",omitempty"`
}

// GroupSpec is a task group.
type GroupSpec struct {
	Name  string
	Count int
	Tasks []TaskSpec

	DiskMB       int   `json:",omitempty"`
	StaticPorts  []int `json:",omitempty"`
	DynamicPorts int   `json:",omitempty"`

	Constraints []ConstraintSpec `json:",omitempty"`
	Affinities  []AffinitySpec   `json:",omitempty"`
	Spreads     []SpreadSpec     `json:",omitempty"`
	Separate    []RuleSpec       `json:",omitempty"`
	Colocate    []RuleSpec       `json:",omitempty"`

	Update     *UpdateSpec     `json:",omitempty"`
	Reschedule *RescheduleSpec `json:",omitempty"`

	// MaxDisconnect and StopAfter are max_client_disconnect and
	// stop_after_client_disconnect. A job may have one of them.
	MaxDisconnect time.Duration `json:",omitempty"`
	StopAfter     time.Duration `json:",omitempty"`

	// Hold is interrupted = "fail" of the reschedule block, and Protected is
	// preemptible = false.
	Hold      bool `json:",omitempty"`
	Protected bool `json:",omitempty"`
}

// JobSpec is a job.
type JobSpec struct {
	Name      string
	Namespace string `json:",omitempty"`

	// Type is "service" when empty.
	Type     string `json:",omitempty"`
	Priority int    `json:",omitempty"`

	// App is the value of the meta key "app", which the separate and
	// colocate rules select.
	App string `json:",omitempty"`

	// Rev goes into the environment of the tasks: another value makes a
	// destructive update.
	Rev int `json:",omitempty"`

	// Label goes into the meta of the job: another value alone makes a
	// new version of it.
	Label int `json:",omitempty"`

	Pool        string           `json:",omitempty"`
	DCs         []string         `json:",omitempty"`
	Constraints []ConstraintSpec `json:",omitempty"`
	Affinities  []AffinitySpec   `json:",omitempty"`
	Spreads     []SpreadSpec     `json:",omitempty"`
	Groups      []GroupSpec
}

func buildConstraints(specs []ConstraintSpec) []*structs.Constraint {
	var out []*structs.Constraint
	for _, c := range specs {
		out = append(out, &structs.Constraint{LTarget: c.L, RTarget: c.R, Operand: c.Op})
	}
	return out
}

func buildAffinities(specs []AffinitySpec) []*structs.Affinity {
	var out []*structs.Affinity
	for _, a := range specs {
		out = append(out, &structs.Affinity{LTarget: a.L, RTarget: a.R, Operand: a.Op, Weight: int8(a.Weight)})
	}
	return out
}

func buildSpreads(specs []SpreadSpec) []*structs.Spread {
	var out []*structs.Spread
	for _, s := range specs {
		spread := &structs.Spread{Attribute: s.Attribute, Weight: int8(s.Weight)}
		for _, t := range s.Targets {
			spread.SpreadTarget = append(spread.SpreadTarget, &structs.SpreadTarget{Value: t.Value, Percent: uint8(t.Percent)})
		}
		out = append(out, spread)
	}
	return out
}

func buildRules(specs []RuleSpec) []*structs.AllocAffinity {
	var out []*structs.AllocAffinity
	for _, r := range specs {
		out = append(out, &structs.AllocAffinity{
			Selector: map[string]string{"app": r.App}, Scope: r.Scope, Weight: int8(r.Weight), Required: r.Weight == 0,
		})
	}
	return out
}

// Build returns the job, with its defaults set and validated. The error is
// that of the validation: such a job could not be registered.
func (s JobSpec) Build() (*structs.Job, error) {
	j := &structs.Job{
		Region:      Region,
		Namespace:   s.Namespace,
		ID:          s.Name,
		Name:        s.Name,
		Type:        s.Type,
		Priority:    s.Priority,
		NodePool:    s.Pool,
		Datacenters: slices.Clone(s.DCs),
		Constraints: buildConstraints(s.Constraints),
		Affinities:  buildAffinities(s.Affinities),
		Spreads:     buildSpreads(s.Spreads),
		Meta:        map[string]string{"label": fmt.Sprint(s.Label)},
		Status:      structs.JobStatusPending,
	}
	if j.Type == "" {
		j.Type = structs.JobTypeService
	}
	if j.Priority == 0 {
		j.Priority = structs.JobDefaultPriority
	}
	if len(j.Datacenters) == 0 {
		j.Datacenters = []string{"*"}
	}
	if s.App != "" {
		j.Meta["app"] = s.App
	}
	for _, g := range s.Groups {
		j.TaskGroups = append(j.TaskGroups, g.build(j, s.Rev))
		if j.Type == structs.JobTypeSystem && g.Update != nil {
			// The system scheduler reads the block of the job
			j.Update = structs.UpdateStrategy{Stagger: 30 * time.Second, MaxParallel: g.Update.MaxParallel}
		}
	}
	j.Canonicalize()
	if err := j.Validate(); err != nil {
		return nil, err
	}
	// The validation lets a request of 0 devices pass (finding SR0-009), which
	// no node can ever satisfy
	for _, tg := range j.TaskGroups {
		for _, t := range tg.Tasks {
			for _, d := range t.Resources.Devices {
				if d.Count == 0 {
					return nil, fmt.Errorf("task %s asks for 0 of %s", t.Name, d.Name)
				}
			}
		}
	}
	return j, nil
}

func (g GroupSpec) build(j *structs.Job, rev int) *structs.TaskGroup {
	tg := &structs.TaskGroup{
		Name:          g.Name,
		Count:         g.Count,
		Constraints:   buildConstraints(g.Constraints),
		Affinities:    buildAffinities(g.Affinities),
		Spreads:       buildSpreads(g.Spreads),
		Separate:      buildRules(g.Separate),
		Colocate:      buildRules(g.Colocate),
		EphemeralDisk: &structs.EphemeralDisk{SizeMB: max(g.DiskMB, 10)},
		RestartPolicy: structs.NewRestartPolicy(j.Type),
	}
	if len(g.StaticPorts) > 0 || g.DynamicPorts > 0 {
		nw := &structs.NetworkResource{Mode: "host"}
		for _, p := range g.StaticPorts {
			nw.ReservedPorts = append(nw.ReservedPorts, structs.Port{Label: fmt.Sprintf("static%d", p), Value: p})
		}
		for i := range g.DynamicPorts {
			nw.DynamicPorts = append(nw.DynamicPorts, structs.Port{Label: fmt.Sprintf("dynamic%d", i)})
		}
		tg.Networks = structs.Networks{nw}
	}
	for _, t := range g.Tasks {
		task := &structs.Task{
			Name:      t.Name,
			Driver:    "exec",
			Config:    map[string]any{"command": "/bin/true"},
			Env:       map[string]string{"REV": fmt.Sprint(rev)},
			LogConfig: structs.DefaultLogConfig(),
			Resources: &structs.Resources{CPU: t.CPU, Cores: t.Cores, MemoryMB: t.MemoryMB},

			KillExitDone: t.ExitDone,
			KillTimeout:  t.Kill,
		}
		task.LogConfig.MaxFiles, task.LogConfig.MaxFileSizeMB = 1, 1
		if t.Hook != "" {
			task.Lifecycle = &structs.TaskLifecycleConfig{Hook: t.Hook, Sidecar: t.Sidecar}
		}
		for _, d := range t.Devices {
			task.Resources.Devices = append(task.Resources.Devices, &structs.RequestedDevice{Name: d.Name, Count: uint64(d.Count)})
		}
		tg.Tasks = append(tg.Tasks, task)
	}
	service := j.Type == structs.JobTypeService
	if j.Type == structs.JobTypeSysBatch {
		tg.ReschedulePolicy = &structs.ReschedulePolicy{}
		tg.RestartPolicy = structs.NewRestartPolicy(structs.JobTypeBatch)
	}
	if g.Update != nil && (service || j.Type == structs.JobTypeSystem) {
		tg.Update = structs.DefaultUpdateStrategy.Copy()
		tg.Update.MaxParallel = g.Update.MaxParallel
		tg.Update.Canary = g.Update.Canary
	}
	if service || j.Type == structs.JobTypeBatch {
		if service {
			tg.Migrate = structs.DefaultMigrateStrategy()
		}
		tg.ReschedulePolicy = structs.NewReschedulePolicy(j.Type)
		if r := g.Reschedule; r != nil {
			tg.ReschedulePolicy = &structs.ReschedulePolicy{
				Attempts: r.Attempts, Interval: time.Hour, Delay: r.Delay, DelayFunction: r.Function,
				MaxDelay: 10 * time.Minute, Unlimited: r.Attempts == 0,
			}
			if r.Attempts == 0 {
				tg.ReschedulePolicy.Interval = 0
			}
			if r.Off {
				tg.ReschedulePolicy = &structs.ReschedulePolicy{}
			}
		}
	}
	if g.Hold {
		tg.ReschedulePolicy.Interrupted = structs.RescheduleInterruptedFail
	}
	if g.Protected {
		tg.Preemptible = pointer.Of(false)
	}
	if g.MaxDisconnect != 0 {
		tg.MaxClientDisconnect = &g.MaxDisconnect
	}
	if g.StopAfter != 0 {
		tg.StopAfterClientDisconnect = &g.StopAfter
	}
	return tg
}
