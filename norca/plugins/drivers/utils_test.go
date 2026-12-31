// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drivers

import (
	"reflect"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers/proto"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResourceUsageRoundTrip(t *testing.T) {
	input := &ResourceUsage{
		CpuStats: &CpuStats{
			SystemMode:       0,
			UserMode:         0.9963907032120152,
			TotalTicks:       21.920595295932515,
			ThrottledPeriods: 2321,
			ThrottledTime:    123,
			Percent:          0.9963906952696598,
			Measured:         []string{"System Mode", "User Mode", "Percent"},
		},
		MemoryStats: &MemoryStats{
			RSS:            25681920,
			Swap:           15681920,
			Usage:          12,
			MaxUsage:       23,
			KernelUsage:    34,
			KernelMaxUsage: 45,
			Measured:       []string{"RSS", "Swap"},
		},
	}

	parsed := resourceUsageFromProto(resourceUsageToProto(input))

	require.EqualValues(t, parsed, input)
}

func TestTaskConfigRoundTrip(t *testing.T) {

	input := &TaskConfig{
		ID:            uuid.Generate(),
		JobName:       "job",
		JobID:         "job-id",
		TaskGroupName: "group",
		Name:          "task",
		Namespace:     "default",
		NodeName:      "node-1",
		NodeID:        uuid.Generate(),
		Env:           map[string]string{"gir": "zim"},
		DeviceEnv:     map[string]string{"foo": "bar"},
		Resources: &Resources{
			NomadResources: &structs.AllocatedTaskResources{
				Cpu: structs.AllocatedCpuResources{
					CpuShares: int64(100),
				},
				Memory: structs.AllocatedMemoryResources{
					MemoryMB: int64(300),
				},
			},
			LinuxResources: &LinuxResources{
				MemoryLimitBytes: 300 * 1024 * 1024,
				CPUShares:        100,
				PercentTicks:     float64(100) / float64(3200),
			},
			Ports: &structs.AllocatedPorts{
				{
					Label:  "port",
					Value:  23456,
					To:     8080,
					HostIP: "10.0.0.1",
				},
			},
		},
		Devices: []*DeviceConfig{
			{
				TaskPath:    "task",
				HostPath:    "host",
				Permissions: "perms",
			},
		},
		Mounts: []*MountConfig{
			{
				TaskPath:        "task",
				HostPath:        "host",
				Readonly:        true,
				PropagationMode: "private",
			},
		},
		User:       "user",
		AllocDir:   "allocDir",
		StdoutPath: "stdout",
		StderrPath: "stderr",
		AllocID:    uuid.Generate(),
		NetworkIsolation: &NetworkIsolationSpec{
			Mode:   NetIsolationModeGroup,
			Path:   "path",
			Labels: map[string]string{"net": "abc"},
		},
		DNS: &DNSConfig{
			Servers:  []string{"8.8.8.8"},
			Searches: []string{".consul"},
			Options:  []string{"ndots:2"},
		},
	}

	parsed := taskConfigFromProto(taskConfigToProto(input))

	require.EqualValues(t, input, parsed)

}

func Test_networkCreateRequestFromProto(t *testing.T) {
	testCases := []struct {
		inputPB        *proto.CreateNetworkRequest
		expectedOutput *NetworkCreateRequest
		name           string
	}{
		{
			inputPB:        nil,
			expectedOutput: nil,
			name:           "nil safety",
		},
		{
			inputPB: &proto.CreateNetworkRequest{
				AllocId:  "59598b74-86e9-16ee-eb54-24c62935cc7c",
				Hostname: "foobar",
			},
			expectedOutput: &NetworkCreateRequest{
				Hostname: "foobar",
			},
			name: "generic 1",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actualOutput := networkCreateRequestFromProto(tc.inputPB)
			assert.Equal(t, tc.expectedOutput, actualOutput, tc.name)
		})
	}
}

func TestLinuxCPUShares(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, 2, LinuxCPUShares(0))
	must.Eq(t, 2, LinuxCPUShares(1))
	must.Eq(t, 1000, LinuxCPUShares(1000))
	must.Eq(t, 262144, LinuxCPUShares(262144))
	must.Eq(t, 262144, LinuxCPUShares(1_000_000))
}

// What the client gives a driver arrives at an external one. The configuration
// has a value in each field, so that a new field is not forgotten.
func TestTaskConfig_RoundTrip(t *testing.T) {
	ci.Parallel(t)
	config := &TaskConfig{
		ID: "id", JobName: "job", JobID: "job-id", TaskGroupName: "group", ParentJobID: "parent",
		Name: "task", Namespace: "ns", NodeName: "node", NodeID: "node-id",
		Env:       map[string]string{"a": "1"},
		DeviceEnv: map[string]string{"b": "2"},
		Resources: &Resources{
			NomadResources: &structs.AllocatedTaskResources{
				Cpu:    structs.AllocatedCpuResources{CpuShares: 100},
				Memory: structs.AllocatedMemoryResources{MemoryMB: 1, MemoryMaxMB: 2},
				Networks: structs.Networks{{
					Device: "eth0", CIDR: "10.0.0.1/32", IP: "10.0.0.1", MBits: 1,
					ReservedPorts: []structs.Port{{Label: "r", Value: 80}},
					DynamicPorts:  []structs.Port{{Label: "d", Value: 20000}},
				}},
			},
			LinuxResources: &LinuxResources{
				CPUPeriod: 1, CPUQuota: 2, CPUShares: 3, MemoryLimitBytes: 4, OOMScoreAdj: 5,
				CpusetCpus: "0-1", CpusetCgroupPath: "/cg", PercentTicks: 6,
			},
			Ports: &structs.AllocatedPorts{{Label: "p", Value: 1, To: 2, HostIP: "10.0.0.1"}},
		},
		Devices:         []*DeviceConfig{{TaskPath: "/dev/a", HostPath: "/dev/b", Permissions: "rwm"}},
		Mounts:          []*MountConfig{{TaskPath: "/a", HostPath: "/b", Readonly: true, PropagationMode: "private"}},
		User:            "nobody",
		AllocDir:        "/alloc",
		rawDriverConfig: []byte{1},
		StdoutPath:      "/out",
		StderrPath:      "/err",
		AllocID:         "alloc",
		NetworkIsolation: &NetworkIsolationSpec{
			Mode: NetIsolationModeGroup, Path: "/ns", Labels: map[string]string{"c": "3"},
			HostsConfig: &HostsConfig{Hostname: "h", Address: "10.0.0.2"},
		},
		DNS:     &DNSConfig{Servers: []string{"1.1.1.1"}, Searches: []string{"x"}, Options: []string{"y"}},
		Cluster: "history",
	}
	v := reflect.ValueOf(*config)
	for i := range v.NumField() {
		must.False(t, v.Field(i).IsZero(), must.Sprintf("the test has no value for %s", v.Type().Field(i).Name))
	}
	got := taskConfigFromProto(taskConfigToProto(config))
	config.Cluster = "" // only for drivers in the client
	must.Eq(t, config, got)
}

// A driver measures the memory of a task alone, or nothing.
func TestTaskStats_NotMeasured(t *testing.T) {
	ci.Parallel(t)
	for _, usage := range []*ResourceUsage{nil, {}, {MemoryStats: &MemoryStats{RSS: 1}}, {CpuStats: &CpuStats{Percent: 1}}} {
		pb, err := TaskStatsToProto(&TaskResourceUsage{
			ResourceUsage: usage, Timestamp: 1, Pids: map[string]*ResourceUsage{"1": usage},
		})
		must.NoError(t, err)
		stats, err := TaskStatsFromProto(pb)
		must.NoError(t, err)
		must.NotNil(t, stats.ResourceUsage.CpuStats)
		must.NotNil(t, stats.ResourceUsage.MemoryStats)
		if usage != nil && usage.MemoryStats != nil {
			must.Eq(t, 1, stats.ResourceUsage.MemoryStats.RSS)
		}
	}
}

// The address of the allocation is only for internal drivers: an external one gets the
// same bytes as without it.
func TestNetworkStatus_NotInTheProtocol(t *testing.T) {
	ci.Parallel(t)
	config := func(status *NetworkStatus) *TaskConfig {
		return &TaskConfig{ID: "id", NetworkIsolation: &NetworkIsolationSpec{
			Mode: NetIsolationModeGroup, Path: "/ns", NetworkStatus: status,
		}}
	}
	with := config(&NetworkStatus{Mode: "bridge", Interface: "eth0", Addresses: []string{"172.26.64.9", "fd00::9"}})
	without := config(nil)
	must.Eq(t, taskConfigToProto(without).String(), taskConfigToProto(with).String())
	must.Eq(t, without.NetworkIsolation, taskConfigFromProto(taskConfigToProto(with)).NetworkIsolation)
}
