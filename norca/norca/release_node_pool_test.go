// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// testPoolPack returns a node pool, a namespace, and a job of the namespace
// in the pool: desc is the description of the pool. (A namespace can't name
// the pool: this build of the servers refuses node_pool_config.)
func testPoolPack(desc string) []*structs.ReleaseResource {
	job := testReleaseJob("gpu-web")
	job.Namespace = "gpu-ns"
	job.NodePool = "gpu"
	return []*structs.ReleaseResource{
		{Type: structs.ReleaseResourceJob, Job: job},
		{Type: structs.ReleaseResourceNamespace, Namespace: &structs.Namespace{Name: "gpu-ns"}},
		{Type: structs.ReleaseResourceNodePool, NodePool: &structs.NodePool{
			Name: "gpu", Description: desc, Meta: map[string]string{"tier": "gpu"},
		}},
	}
}

func (c *releaseTestClient) nodePool(name string) *structs.NodePool {
	c.t.Helper()
	pool, err := c.srv.State().NodePoolByName(nil, name)
	must.NoError(c.t, err)
	return pool
}

func (c *releaseTestClient) putNodePool(pool *structs.NodePool) {
	c.t.Helper()
	var resp structs.GenericResponse
	must.NoError(c.t, msgpackrpc.CallWithCodec(c.codec, "NodePool.UpsertNodePools", &structs.NodePoolUpsertRequest{
		NodePools: []*structs.NodePool{pool}, WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &resp))
}

// A release creates, updates, records and deletes a node pool. It comes
// before the job that runs in it, and is deleted after it.
func TestRelease_NodePool(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	install, err := c.apply("default", "gpu", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "gpu"}, Resources: testPoolPack("v1"),
	})
	must.NoError(t, err)
	must.Eq(t, structs.ReleaseChangeCreate, changeActions(install)["node-pool gpu"])
	pool := c.nodePool("gpu")
	must.NotNil(t, pool)
	must.Eq(t, "v1", pool.Description)
	must.Eq(t, map[string]string{"tier": "gpu"}, pool.Meta)
	job, err := c.srv.State().JobByID(nil, "gpu-ns", "gpu-web")
	must.NoError(t, err)
	must.NotNil(t, job)
	must.Eq(t, "gpu", job.NodePool)
	must.False(t, c.drift("default", "gpu").Drifted)

	// The same pack again leaves the pool as it is; a new description
	// updates it.
	again, err := c.apply("default", "gpu", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "gpu"}, Resources: testPoolPack("v1"),
	})
	must.NoError(t, err)
	must.Eq(t, structs.ReleaseChangeUnchanged, changeActions(again)["node-pool gpu"])
	upgrade, err := c.apply("default", "gpu", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "gpu"}, Resources: testPoolPack("v2"),
	})
	must.NoError(t, err)
	must.Eq(t, structs.ReleaseChangeUpdate, changeActions(upgrade)["node-pool gpu"])
	must.Eq(t, "v2", c.nodePool("gpu").Description)

	// Changed by hand: drift.
	changed := c.nodePool("gpu").Copy()
	changed.Meta = map[string]string{"tier": "cpu"}
	c.putNodePool(changed)
	drift := c.drift("default", "gpu")
	must.True(t, drift.Drifted)
	must.Eq(t, structs.ReleaseResourceNodePool, drift.Resources[0].Type)
	must.Eq(t, "modified", drift.Resources[0].Reason)

	// Uninstalled: the job and the namespace go first, so the pool can go.
	_, err = c.uninstall("default", "gpu", structs.ReleasePropagationBackground)
	must.NoError(t, err)
	must.Nil(t, c.nodePool("gpu"))
}

// The built-in pools all and default are the cluster's: a release can't own
// them, not even in a plan.
func TestRelease_NodePoolBuiltIn(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	for _, name := range []string{structs.NodePoolAll, structs.NodePoolDefault} {
		for _, dryRun := range []bool{true, false} {
			_, err := c.apply("default", "pools", &structs.ReleaseApplyRequest{
				Pack: &structs.ReleasePack{Name: "pools"}, DryRun: dryRun,
				Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceNodePool, NodePool: &structs.NodePool{Name: name}}},
			})
			must.ErrorContains(t, err, "is built in: a release can't own it", must.Sprintf("%s, dry run %v", name, dryRun))
		}
	}
	must.Nil(t, c.get("default", "pools"))
}

// A built-in pool is never deleted by a release, whatever asks for it.
func TestRelease_NodePoolBuiltInNotDeleted(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	op, cancel, err := c.srv.releases.newOp(nil, c.token, "default", "pools", 0)
	must.NoError(t, err)
	defer cancel()

	for _, name := range []string{structs.NodePoolAll, structs.NodePoolDefault} {
		ref := &structs.ReleaseResourceRef{Type: structs.ReleaseResourceNodePool, Name: name}
		must.ErrorContains(t, op.deleteResource(ref), "is built in and is never deleted")
		must.NotNil(t, c.nodePool(name))
	}
}

// A pool that jobs still run in can't be deleted: the endpoint refuses it,
// and its message is what the operation of the release says.
func TestRelease_NodePoolInUse(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	pool := []*structs.ReleaseResource{{Type: structs.ReleaseResourceNodePool, NodePool: &structs.NodePool{Name: "batch"}}}
	_, err := c.apply("default", "pools", &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "pools"}, Resources: pool})
	must.NoError(t, err)

	// A job of somebody else runs in the pool.
	job := mock.Job()
	job.NodePool = "batch"
	var reg structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Job.Register", &structs.JobRegisterRequest{
		Job: job, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace, AuthToken: c.token},
	}, &reg))

	_, err = c.apply("default", "pools", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "pools"}, Atomic: pointer.Of(false),
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceNamespace, Namespace: &structs.Namespace{Name: "other"}}},
	})
	must.ErrorContains(t, err, `node pool "batch" has non-terminal jobs in regions`)
	must.NotNil(t, c.nodePool("batch"))
	rel := c.get("default", "pools")
	must.StrContains(t, rel.Status.LastOperation.Error, `node pool "batch" has non-terminal jobs in regions`)
	owned := false
	for _, ref := range rel.Status.Resources {
		owned = owned || ref.Type == structs.ReleaseResourceNodePool && ref.Name == "batch"
	}
	must.True(t, owned, must.Sprint("the release no longer lists the pool it could not delete"))
}

// A plan checks a node pool as its endpoint does: its name and description,
// and the scheduler configuration, which the servers do not take.
func TestRelease_PlanValidatesNodePool(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	resp, err := c.apply("default", "pools", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "pools"}, DryRun: true,
		Resources: []*structs.ReleaseResource{
			{Type: structs.ReleaseResourceNodePool, NodePool: &structs.NodePool{
				Name: "spread", SchedulerConfiguration: &structs.NodePoolSchedulerConfiguration{
					SchedulerAlgorithm: structs.SchedulerAlgorithmSpread,
				},
			}},
			{Type: structs.ReleaseResourceNodePool, NodePool: &structs.NodePool{Name: "bad name"}},
		},
	})
	must.NoError(t, err)
	errs := map[string]string{}
	for _, ch := range resp.Changes {
		errs[ch.Name] = ch.Error
	}
	must.StrContains(t, errs["spread"], "node pool scheduler_config is not supported")
	must.StrContains(t, errs["bad name"], "invalid name")

	// The apply is refused by the endpoint with the same message.
	_, err = c.apply("default", "pools", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "pools"}, Atomic: pointer.Of(false),
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceNodePool, NodePool: &structs.NodePool{
			Name: "spread", SchedulerConfiguration: &structs.NodePoolSchedulerConfiguration{
				SchedulerAlgorithm: structs.SchedulerAlgorithmSpread,
			},
		}}},
	})
	must.ErrorContains(t, err, "node pool scheduler_config is not supported")
	must.Nil(t, c.nodePool("spread"))
}

// A node pool needs the node pool capabilities of the endpoint, not a
// management token: write to apply it, read to plan it.
func TestRelease_NodePoolACL(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()

	const releases = `namespace "default" {
  object "rigger.norca.io/Release" { capabilities = ["read", "write"] }
}
`
	writer := mock.CreatePolicyAndToken(t, store, 1000, "pool-writer", releases+`node_pool "team-*" { policy = "write" }`)
	reader := mock.CreatePolicyAndToken(t, store, 1002, "pool-reader", releases+`node_pool "team-*" { policy = "read" }`)
	pool := func(name string) []*structs.ReleaseResource {
		return []*structs.ReleaseResource{{Type: structs.ReleaseResourceNodePool, NodePool: &structs.NodePool{Name: name}}}
	}
	apply := func(token, name string, dryRun bool, resources []*structs.ReleaseResource) (*structs.ReleaseApplyResponse, error) {
		return c.applyAs(token, "default", name, &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "pools"}, DryRun: dryRun, Atomic: pointer.Of(false), Resources: resources,
		})
	}

	_, err := apply(writer.SecretID, "team", false, pool("team-a"))
	must.NoError(t, err)
	must.NotNil(t, c.nodePool("team-a"))

	_, err = apply(writer.SecretID, "other", false, pool("other-a"))
	must.ErrorContains(t, err, "Permission denied")
	must.Nil(t, c.nodePool("other-a"))

	plan, err := apply(reader.SecretID, "team", true, pool("team-a"))
	must.NoError(t, err)
	must.Eq(t, structs.ReleaseChangeUnchanged, plan.Changes[0].Action)
	must.Eq(t, "", plan.Changes[0].Error)

	// The writer may delete the pool too: an uninstall removes it.
	_, err = c.applyAs(writer.SecretID, "default", "team", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "pools"}, Atomic: pointer.Of(false),
	})
	must.NoError(t, err)
	must.Nil(t, c.nodePool("team-a"))
}
