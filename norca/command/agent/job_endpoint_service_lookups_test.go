// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"testing"
	"time"

	api "github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestApiTaskToStructsTask_ServiceLookups(t *testing.T) {
	ci.Parallel(t)

	apiTask := &api.Task{
		Name: "t",
		ServiceLookups: []*api.ServiceLookup{{
			Label:       "sentinels",
			Service:     "cache-sentinel",
			Namespace:   "prod",
			Datacenters: []string{"dc-1", "dc-2"},
			Tag:         "primary",
			Min:         pointer.Of(3),
			Timeout:     pointer.Of(2 * time.Minute),
			ExcludeSelf: true,
			Scheme:      "redis",
			Port:        pointer.Of(false),
			Separator:   pointer.Of(";"),
		}},
	}

	apiTask.Canonicalize(&api.TaskGroup{Name: pointer.Of("g")}, &api.Job{})

	structsTask := &structs.Task{}
	ApiTaskToStructsTask(&structs.Job{}, &structs.TaskGroup{}, apiTask, structsTask)

	must.Eq(t, []*structs.ServiceLookup{{
		Label:       "sentinels",
		Service:     "cache-sentinel",
		Namespace:   "prod",
		Datacenters: []string{"dc-1", "dc-2"},
		Tag:         "primary",
		Min:         3,
		Timeout:     2 * time.Minute,
		ExcludeSelf: true,
		Scheme:      "redis",
		Port:        false,
		Separator:   ";",
	}}, structsTask.ServiceLookups)
}
