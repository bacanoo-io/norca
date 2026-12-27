// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package mock

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// An allocation that names another job than the one it carries is found by no
// lookup of its job.
func TestAllocs_FitTheirJob(t *testing.T) {
	ci.Parallel(t)

	node := Node()
	for name, alloc := range map[string]*structs.Allocation{
		"Alloc":                             Alloc(),
		"MinAlloc":                          MinAlloc(),
		"AllocWithoutReservedPort":          AllocWithoutReservedPort(),
		"AllocForNode":                      AllocForNode(node),
		"AllocForNodeWithoutReservedPort":   AllocForNodeWithoutReservedPort(node),
		"SysBatchAlloc":                     SysBatchAlloc(),
		"SystemAlloc":                       SystemAlloc(),
		"BatchAlloc":                        BatchAlloc(),
		"ConnectAlloc":                      ConnectAlloc(),
		"ConnectNativeAlloc":                ConnectNativeAlloc("bridge"),
		"ConnectIngressGatewayAlloc":        ConnectIngressGatewayAlloc("bridge"),
		"BatchConnectAlloc":                 BatchConnectAlloc(),
		"LifecycleAlloc":                    LifecycleAlloc(),
		"LifecycleAllocFromTasks":           LifecycleAllocFromTasks([]LifecycleTaskDef{{Name: "main", RunFor: "1s"}}),
		"LifecycleAllocWithPoststopDeploy":  LifecycleAllocWithPoststopDeploy(),
		"LifecycleAllocWithPoststartDeploy": LifecycleAllocWithPoststartDeploy(),
	} {
		t.Run(name, func(t *testing.T) {
			must.Eq(t, alloc.Job.ID, alloc.JobID)
			must.Eq(t, alloc.Job.Namespace, alloc.Namespace)
			group := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
			must.NotNil(t, group)
			for _, task := range group.Tasks {
				must.MapContainsKey(t, alloc.AllocatedResources.Tasks, task.Name)
			}
			must.MapLen(t, len(group.Tasks), alloc.AllocatedResources.Tasks)
			for task := range alloc.TaskResources {
				must.NotNil(t, group.LookupTask(task), must.Sprintf("the job has no task %q", task))
			}
		})
	}
}
