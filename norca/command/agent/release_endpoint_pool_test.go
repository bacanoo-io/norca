// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/shoenig/test/must"
)

// A release request rendered with the API types carries its node pools into
// the request of the servers.
func TestReleaseRequestFromRendered_NodePool(t *testing.T) {
	ci.Parallel(t)

	rendered := &api.ReleaseApplyRequest{
		Resources: []*api.ReleaseResource{
			{Type: api.ReleaseResourceNodePool, NodePool: &api.NodePool{
				Name: "gpu", Description: "GPU nodes", Meta: map[string]string{"tier": "gpu"},
				SchedulerConfiguration: &api.NodePoolSchedulerConfiguration{
					SchedulerAlgorithm:            api.SchedulerAlgorithmSpread,
					MemoryOversubscriptionEnabled: pointer.Of(true),
				},
			}},
		},
	}

	req, err := releaseRequestFromRendered("app", rendered, "default")
	must.NoError(t, err)
	must.Len(t, 1, req.Resources)

	pool := req.Resources[0].NodePool
	must.NotNil(t, pool)
	must.Eq(t, "gpu", pool.Name)
	must.Eq(t, "GPU nodes", pool.Description)
	must.Eq(t, map[string]string{"tier": "gpu"}, pool.Meta)
	must.NotNil(t, pool.SchedulerConfiguration)
	must.Eq(t, "spread", string(pool.SchedulerConfiguration.SchedulerAlgorithm))
	must.True(t, *pool.SchedulerConfiguration.MemoryOversubscriptionEnabled)
}
