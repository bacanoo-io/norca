// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
)

// ExclusiveKeys names what a node can have once only and an allocation of the task group
// takes: the place of its job or of its group on the node (distinct_hosts), and its
// static ports.
func ExclusiveKeys(job *structs.Job, tg *structs.TaskGroup) []string {
	var keys []string
	if scheduler.EnforcesDistinctHosts(job.Constraints) {
		keys = append(keys, "job/"+job.Namespace+"/"+job.ID)
	}
	if scheduler.EnforcesDistinctHosts(tg.Constraints) {
		keys = append(keys, "group/"+job.Namespace+"/"+job.ID+"/"+tg.Name)
	}
	ports := func(networks structs.Networks) {
		for _, network := range networks {
			if network == nil {
				continue
			}
			for _, port := range network.ReservedPorts {
				if port.Value > 0 {
					name := port.HostNetwork
					if name == "" {
						name = "default"
					}
					keys = append(keys, fmt.Sprintf("port/%s/%d", name, port.Value))
				}
			}
		}
	}
	ports(tg.Networks)
	for _, task := range tg.Tasks {
		if task.Resources != nil {
			ports(task.Resources.Networks)
		}
	}
	return keys
}

// haveCommon reports whether two lists of keys share one. They are a few keys long.
func haveCommon(a, b []string) bool {
	return slices.ContainsFunc(a, func(key string) bool { return slices.Contains(b, key) })
}
