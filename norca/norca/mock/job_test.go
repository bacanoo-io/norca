// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package mock

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A server registers only valid jobs: a test with another one checks something
// that no region has.
func TestJobs_Valid(t *testing.T) {
	ci.Parallel(t)

	scaled, _ := JobWithScalingPolicy()
	resources := structs.Resources{CPU: 100, MemoryMB: 100}
	for name, job := range map[string]*structs.Job{
		"Job":                             Job(),
		"MinJob":                          MinJob(),
		"JobWithScalingPolicy":            scaled,
		"MultiTaskGroupJob":               MultiTaskGroupJob(),
		"SystemBatchJob":                  SystemBatchJob(),
		"BatchJob":                        BatchJob(),
		"SystemJob":                       SystemJob(),
		"PeriodicJob":                     PeriodicJob(),
		"MaxParallelJob":                  MaxParallelJob(),
		"BigBenchmarkJob":                 BigBenchmarkJob(),
		"ConnectJob":                      ConnectJob(),
		"ConnectNativeJob":                ConnectNativeJob("bridge"),
		"ConnectIngressGatewayJob":        ConnectIngressGatewayJob("bridge", true),
		"ConnectTerminatingGatewayJob":    ConnectTerminatingGatewayJob("bridge", true),
		"ConnectMeshGatewayJob":           ConnectMeshGatewayJob("bridge", true),
		"BatchConnectJob":                 BatchConnectJob(),
		"LifecycleJob":                    LifecycleJob(),
		"LifecycleJobWithPoststopDeploy":  LifecycleJobWithPoststopDeploy(),
		"LifecycleJobWithPoststartDeploy": LifecycleJobWithPoststartDeploy(),
		"VariableLifecycleJob":            VariableLifecycleJob(resources, 1, 1, 1),
		"CSIPluginJob controller":         CSIPluginJob("controller", "p"),
		"CSIPluginJob node":               CSIPluginJob("node", "p"),
	} {
		t.Run(name, func(t *testing.T) {
			job.Canonicalize()
			must.NoError(t, job.Validate())
		})
	}
}
