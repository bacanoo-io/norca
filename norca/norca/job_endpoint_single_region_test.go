// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// A job runs in one region: these tests run a federation of two regions and
// check that a job registered or stopped in one region leaves the other
// region untouched.

// federation is a federation of in-process test servers, one per region,
// with a ready node registered in each region.
type federation struct {
	t       *testing.T
	servers map[string]*Server
}

// newFederation starts one server per region, joins them and registers a node
// in the datacenter "<region>-1" of every region.
func newFederation(t *testing.T, regions ...string) *federation {
	f := &federation{t: t, servers: map[string]*Server{}}

	var all []*Server
	for _, region := range regions {
		s, cleanup := TestServer(t, func(cfg *Config) {
			cfg.Region = region
			cfg.BootstrapExpect = 1
			cfg.NumSchedulers = 1
		})
		t.Cleanup(cleanup)
		f.servers[region] = s
		all = append(all, s)
	}
	TestJoin(t, all...)

	for _, s := range all {
		waitForStableLeadership(t, []*Server{s})
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
			return len(s.Regions()) == len(regions)
		}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
	}

	for _, region := range regions {
		node := mock.Node()
		node.Datacenter = region + "-1"
		req := &structs.NodeRegisterRequest{
			Node:         node,
			WriteRequest: structs.WriteRequest{Region: region},
		}
		var resp structs.NodeUpdateResponse
		must.NoError(t, f.servers[region].RPC("Node.Register", req, &resp))
	}
	return f
}

// cutFrom removes the route from the server of one region to another region,
// so that any cross-region call from it fails.
func (f *federation) cutFrom(from, to string) {
	s := f.servers[from]
	s.peerLock.Lock()
	defer s.peerLock.Unlock()
	delete(s.peers, to)
}

// regionJob returns a service job of the given region whose task group has
// an update strategy, so that its registration creates a deployment.
func regionJob(region string) *structs.Job {
	job := mock.Job()
	job.ID = "web"
	job.Name = "web"
	job.Region = region
	job.Datacenters = []string{region + "-1"}
	job.TaskGroups[0].Count = 1
	update := *structs.DefaultUpdateStrategy
	update.MinHealthyTime = 0
	update.ProgressDeadline = 0
	job.Update = update
	job.TaskGroups[0].Update = &update
	return job
}

// register submits a job to a region.
func (f *federation) register(region string, job *structs.Job) {
	f.t.Helper()
	req := &structs.JobRegisterRequest{
		Job:          job.Copy(),
		WriteRequest: structs.WriteRequest{Region: region, Namespace: job.Namespace},
	}
	var resp structs.JobRegisterResponse
	must.NoError(f.t, f.servers[region].RPC("Job.Register", req, &resp))
}

// waitDeployment waits until the region has a deployment of the job.
func (f *federation) waitDeployment(region string, job *structs.Job) *structs.Deployment {
	f.t.Helper()
	var d *structs.Deployment
	must.Wait(f.t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		var err error
		d, err = f.servers[region].State().LatestDeploymentByJobID(nil, job.Namespace, job.ID)
		must.NoError(f.t, err)
		return d != nil
	}), wait.Timeout(20*time.Second), wait.Gap(50*time.Millisecond)))
	return d
}

func TestJob_SingleRegion_RegisterLeavesOtherRegion(t *testing.T) {
	ci.Parallel(t)
	f := newFederation(t, "r1", "r2")

	// With the route from r1 to r2 cut, the registration in r1 still
	// succeeds: it makes no call to r2.
	f.cutFrom("r1", "r2")

	job := regionJob("r1")
	f.register("r1", job)

	d := f.waitDeployment("r1", job)
	must.Eq(t, structs.DeploymentStatusRunning, d.Status)

	stored, err := f.servers["r1"].State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.NotNil(t, stored)
	must.Eq(t, "r1", stored.Region)

	// r2 has neither the job nor a deployment of it.
	got, err := f.servers["r2"].State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Nil(t, got)
	d2, err := f.servers["r2"].State().LatestDeploymentByJobID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Nil(t, d2)
}

func TestJob_SingleRegion_DeregisterLeavesOtherRegion(t *testing.T) {
	ci.Parallel(t)
	f := newFederation(t, "r1", "r2")

	// The same job ID in both regions: two independent jobs, each
	// submitted to its own region.
	j1, j2 := regionJob("r1"), regionJob("r2")
	f.register("r1", j1)
	f.register("r2", j2)
	f.waitDeployment("r1", j1)
	f.waitDeployment("r2", j2)

	req := &structs.JobDeregisterRequest{
		JobID:        j1.ID,
		WriteRequest: structs.WriteRequest{Region: "r1", Namespace: j1.Namespace},
	}
	var resp structs.JobDeregisterResponse
	must.NoError(t, f.servers["r1"].RPC("Job.Deregister", req, &resp))

	stopped, err := f.servers["r1"].State().JobByID(nil, j1.Namespace, j1.ID)
	must.NoError(t, err)
	must.NotNil(t, stopped)
	must.True(t, stopped.Stop)

	// The job of r2 keeps running: not stopped, and its allocations are
	// still wanted.
	running, err := f.servers["r2"].State().JobByID(nil, j2.Namespace, j2.ID)
	must.NoError(t, err)
	must.NotNil(t, running)
	must.False(t, running.Stop)
	allocs, err := f.servers["r2"].State().AllocsByJob(nil, j2.Namespace, j2.ID, false)
	must.NoError(t, err)
	must.SliceNotEmpty(t, allocs)
	for _, alloc := range allocs {
		must.Eq(t, structs.AllocDesiredStatusRun, alloc.DesiredStatus)
	}
}
