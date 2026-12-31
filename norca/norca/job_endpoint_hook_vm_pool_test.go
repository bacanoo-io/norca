// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"slices"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

// inPool gives the VM a pool, "" for none.
func inPool(name string) func(*structs.TaskGroup, *structs.Task) {
	return func(_ *structs.TaskGroup, task *structs.Task) {
		if delete(task.Config, "pool"); name != "" {
			task.Config["pool"] = name
		}
	}
}

// A VM goes only to nodes that have its pool. Without the option each node takes its own
// default, so the job asks for nothing.
func TestJobVM_ConstraintOfThePool(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	const qemu, uefi = "${attr.driver.vm.hypervisor.qemu} is_set", "${attr.driver.vm.firmware.uefi} is_set"
	const fast, slow = "${attr.driver.vm.pool.fast} is_set", "${attr.driver.vm.pool.ssd.v2} is_set"
	job := vmJob(inPool("fast"))
	mustHave := func(version uint64, want ...string) {
		t.Helper()
		must.Eq(t, version, c.storedJob(job).Version)
		must.Eq(t, want, constraintsOfVM(c.storedJob(job).TaskGroups[0]))
	}
	change := func(pool string) *structs.Job {
		changed := c.storedJob(job).Copy()
		inPool(pool)(nil, changed.TaskGroups[0].Tasks[0])
		return changed
	}
	register := func(job *structs.Job) string {
		t.Helper()
		resp, err := c.registerVMJob(job)
		must.NoError(t, err)
		return resp.Warnings
	}

	register(job)
	mustHave(0, qemu, uefi, fast)
	// The same file, and what somebody reads from the servers, change nothing.
	for _, same := range []*structs.Job{job, c.storedJob(job)} {
		var plan structs.JobPlanResponse
		must.NoError(t, c.callJob("Plan", &structs.JobPlanRequest{Job: same, Diff: true, WriteRequest: c.write(job.Namespace)}, &plan))
		must.Eq(t, structs.DiffTypeNone, plan.Diff.Type)
		must.Eq(t, "", register(same))
		mustHave(0, qemu, uefi, fast)
	}
	// The constraint of the pool before goes.
	must.StrContains(t, register(change("ssd.v2")), "the constraint on ${attr.driver.vm.pool.fast} is removed")
	mustHave(1, qemu, uefi, slow)
	must.StrContains(t, register(change("")), "the constraint on ${attr.driver.vm.pool.ssd.v2} is removed")
	mustHave(2, qemu, uefi)

	for _, name := range []string{"${meta.pool}", "../fast", "fast}"} {
		_, err := c.registerVMJob(vmJob(inPool(name)))
		must.ErrorContains(t, err, "config.pool must be the name of a pool")
	}
}

// The whole way: a VM with a pool waits until a node has it, and starts as soon as the pool
// is there, or back.
func TestJobVM_WaitsForItsPool(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 1 })
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitOperatorKinds(t, s)
	c := &certTest{t: t, s: s}
	c.writeVMStore("company", func(spec map[string]any) { spec["default"] = true })

	register := func(node *structs.Node, token string) {
		t.Helper()
		var resp structs.NodeUpdateResponse
		must.NoError(t, s.RPC("Node.Register", &structs.NodeRegisterRequest{Node: node.Copy(),
			WriteRequest: structs.WriteRequest{Region: "global", AuthToken: token}}, &resp))
	}
	addNode := func(pools ...string) *structs.Node {
		node := mock.Node()
		for _, name := range []string{"driver.vm", "driver.vm.hypervisor.qemu", "driver.vm.firmware.uefi", "nomad.service_discovery"} {
			node.Attributes[name] = "true"
		}
		for _, pool := range pools {
			node.Attributes["driver.vm.pool."+pool] = "1"
			node.Attributes["unique.driver.vm.pool."+pool+".total_bytes"] = "1000"
		}
		node.Attributes["nomad.version"] = "1.6.5"
		node.Drivers[structs.VMDriver] = &structs.DriverInfo{Detected: true, Healthy: true}
		node.NodeResources.NodeNetworks = append(node.NodeResources.NodeNetworks, &structs.NodeNetworkResource{Mode: "bridge"})
		node.NodeResources.Networks = append(node.NodeResources.Networks, &structs.NetworkResource{Mode: "bridge"})
		register(node, "")
		return node
	}
	nodesOf := func(job *structs.Job) (nodes []string) {
		allocs, err := s.State().AllocsByJob(nil, job.Namespace, job.ID, true)
		must.NoError(t, err)
		for _, alloc := range allocs {
			nodes = append(nodes, alloc.NodeID)
		}
		return nodes
	}
	waitFor := func(what string, done func() bool) {
		t.Helper()
		testutil.WaitForResult(func() (bool, error) { return done(), fmt.Errorf("waiting for: %s", what) },
			func(err error) { t.Fatal(err) })
	}
	vm := func(change func(*structs.TaskGroup, *structs.Task)) *structs.Job {
		return vmJob(func(tg *structs.TaskGroup, task *structs.Task) {
			task.Resources.MemoryMB = 1024 // a node takes several
			change(tg, task)
		})
	}
	// submit registers the job and waits until it is blocked.
	submit := func(job *structs.Job) {
		t.Helper()
		_, err := c.registerVMJob(job)
		must.NoError(t, err)
		waitFor("the blocked evaluation", func() bool {
			evals, err := s.State().EvalsByJob(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			return slices.ContainsFunc(evals, func(e *structs.Evaluation) bool {
				must.False(t, e.EscapedComputedClass) // the job uses the classes of the nodes
				return e.Status == structs.EvalStatusBlocked
			})
		})
		must.SliceEmpty(t, nodesOf(job))
	}

	for range 3 {
		addNode("local")
	}
	first := vm(inPool("fast"))
	submit(first)
	node := addNode("local", "fast")
	waitFor("the first VM", func() bool { return slices.Equal(nodesOf(first), []string{node.ID}) })

	// The pool is away for a moment.
	away := node.Copy()
	delete(away.Attributes, "driver.vm.pool.fast")
	delete(away.Attributes, "unique.driver.vm.pool.fast.total_bytes")
	register(away, node.SecretID)
	second := vm(inPool("fast"))
	submit(second)
	register(node, node.SecretID)
	waitFor("the second VM", func() bool { return slices.Equal(nodesOf(second), []string{node.ID}) })
	must.Eq(t, []string{node.ID}, nodesOf(first)) // it was left alone

	// The scheduler looks at a job without the option on each node.
	other := vm(func(tg *structs.TaskGroup, _ *structs.Task) { tg.Count = 4 })
	other.TaskGroups[0].Constraints = append(other.TaskGroups[0].Constraints, &structs.Constraint{Operand: structs.ConstraintDistinctHosts})
	_, err := c.registerVMJob(other)
	must.NoError(t, err)
	waitFor("a VM on each node", func() bool { return len(nodesOf(other)) == 4 })
}
