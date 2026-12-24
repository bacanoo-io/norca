// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// The environment of a running task does not change. So a change that gives the task other
// variables than it has needs a new allocation.
func TestTasksUpdated_UpstreamVariables(t *testing.T) {
	ci.Parallel(t)
	alloc := mock.ConnectAlloc()
	tg := alloc.Job.TaskGroups[0]
	tg.Services[0].Connect.SidecarService.Proxy = &structs.ConsulProxy{
		Upstreams: []structs.ConsulUpstream{{DestinationName: "count-api", LocalBindPort: 8080}}}
	env := func(alloc *structs.Allocation) string {
		return taskenv.NewBuilder(mock.Node(), alloc, alloc.Job.TaskGroups[0].Tasks[0], "global").Build().
			ReplaceEnv("${NORCA_UPSTREAM_ADDR_count_api}")
	}
	after := alloc.Copy()
	after.Job = alloc.Job.Copy()
	after.Job.TaskGroups[0].Services[0].Connect.SidecarService.Proxy.Upstreams[0].LocalBindPort = 9090
	must.Eq(t, "127.0.0.1:8080", env(alloc))
	must.Eq(t, "127.0.0.1:9090", env(after))
	must.True(t, structs.TasksUpdated(alloc.Job, after.Job, tg.Name).Modified, must.Sprint("the task keeps the old address, the proxy listens on the new one"))

	// Other values of an upstream are only for the proxy, and so is the order
	proxy := after.Job.TaskGroups[0].Services[0].Connect.SidecarService.Proxy
	proxy.Upstreams = []structs.ConsulUpstream{{DestinationName: "db", LocalBindPort: 5432}, {DestinationName: "count-api", LocalBindPort: 8080}}
	other := after.Job.Copy()
	upstreams := other.TaskGroups[0].Services[0].Connect.SidecarService.Proxy.Upstreams
	upstreams[0], upstreams[1] = upstreams[1], upstreams[0]
	upstreams[0].Datacenter = "dc2"
	must.False(t, structs.TasksUpdated(after.Job, other, tg.Name).Modified)

	// One more upstream is one more variable
	must.True(t, structs.TasksUpdated(alloc.Job, after.Job, tg.Name).Modified)
}

// Two device blocks of the same name: a change of the first one is seen too.
func TestTasksUpdated_TwoDevicesOfAName(t *testing.T) {
	ci.Parallel(t)
	before := mock.Job()
	before.TaskGroups[0].Tasks[0].Resources.Devices = structs.ResourceDevices{{Name: "gpu", Count: 1}, {Name: "gpu", Count: 1}}
	after := before.Copy()
	after.TaskGroups[0].Tasks[0].Resources.Devices[0].Count = 2
	must.NoError(t, after.TaskGroups[0].Tasks[0].Resources.Validate())
	must.True(t, structs.TasksUpdated(after, before, "web").Modified) // as the scheduler asks

	// The order of the blocks does not count
	other := after.Copy()
	devices := other.TaskGroups[0].Tasks[0].Resources.Devices
	devices[0], devices[1] = devices[1], devices[0]
	must.False(t, structs.TasksUpdated(other, after, "web").Modified)
}
