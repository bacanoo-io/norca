// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"strings"
	"testing"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// testVolumePlugin is the CSI plugin of the volumes of the tests: a node
// plugin without a controller, which a register does not ask anything.
const testVolumePlugin = "hostpath"

// registerVolumePlugin registers the CSI plugin of the tests, as the
// fingerprint of a node with its node plugin does.
func (c *releaseTestClient) registerVolumePlugin(index uint64) {
	c.t.Helper()
	node := mock.Node()
	node.CSINodePlugins = map[string]*structs.CSIInfo{
		testVolumePlugin: {PluginID: testVolumePlugin, Healthy: true, NodeInfo: &structs.CSINodeInfo{}},
	}
	must.NoError(c.t, c.srv.State().UpsertNode(structs.MsgTypeTestSetup, index, node))
}

// testReleaseVolume returns a volume of the namespace of the release: share
// is its context, the one field the tests change in place.
func testReleaseVolume(id, share string) *structs.ReleaseResource {
	return &structs.ReleaseResource{Type: structs.ReleaseResourceVolume, Volume: &structs.CSIVolume{
		ID: id, Name: id, ExternalID: "ext-" + id, PluginID: testVolumePlugin,
		Parameters: map[string]string{"pool": "fast"},
		Context:    map[string]string{"share": share},
		MountOptions: &structs.CSIMountOptions{
			FSType: "xfs", MountFlags: []string{"noatime"},
		},
		RequestedCapabilities: []*structs.CSIVolumeCapability{{
			AccessMode:     structs.CSIVolumeAccessModeMultiNodeMultiWriter,
			AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
		}},
	}}
}

func (c *releaseTestClient) volume(id string) *structs.CSIVolume {
	c.t.Helper()
	v, err := c.srv.State().CSIVolumeByID(nil, "default", id)
	must.NoError(c.t, err)
	return v
}

// registerVolume registers a volume by hand.
func (c *releaseTestClient) registerVolume(vol *structs.CSIVolume) {
	c.t.Helper()
	vol = vol.Copy()
	vol.Namespace = "default"
	var resp structs.CSIVolumeRegisterResponse
	must.NoError(c.t, msgpackrpc.CallWithCodec(c.codec, "CSIVolume.Register", &structs.CSIVolumeRegisterRequest{
		Volumes: []*structs.CSIVolume{vol}, WriteRequest: c.writeRequest(),
	}, &resp))
}

// releaseLeaks reports whether a release, its revisions or their content
// hold s anywhere.
func (c *releaseTestClient) releaseLeaks(ns, name, s string) bool {
	c.t.Helper()
	data, err := json.Marshal(c.get(ns, name))
	must.NoError(c.t, err)
	if strings.Contains(string(data), s) {
		return true
	}
	for _, rev := range c.history(ns, name) {
		full := c.revision(ns, name, rev.Revision)
		data, err := json.Marshal(full)
		must.NoError(c.t, err)
		if strings.Contains(string(data), s) {
			return true
		}
		resources, err := structs.DecodeReleaseResources(full.Spec.Content)
		must.NoError(c.t, err)
		data, err = json.Marshal(resources)
		must.NoError(c.t, err)
		if strings.Contains(string(data), s) {
			return true
		}
	}
	return false
}

// A release registers a CSI volume, updates it in place, records it,
// reports its drift and deregisters it at the uninstall.
func TestRelease_Volume(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	c.registerVolumePlugin(900)

	apply := func(share string) *structs.ReleaseApplyResponse {
		t.Helper()
		resp, err := c.apply("default", "vol", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "vol"}, Resources: []*structs.ReleaseResource{testReleaseVolume("data", share)},
		})
		must.NoError(t, err)
		return resp
	}

	must.Eq(t, map[string]string{"volume data": structs.ReleaseChangeCreate}, changeActions(apply("/a")))
	vol := c.volume("data")
	must.NotNil(t, vol)
	must.Eq(t, "ext-data", vol.ExternalID)
	must.Eq(t, map[string]string{"share": "/a"}, vol.Context)
	ref := c.get("default", "vol").Status.Resources[0]
	must.Eq(t, "default", ref.Namespace)
	must.StrHasPrefix(t, releaseVariableHashPrefix, ref.Hash)
	must.False(t, c.drift("default", "vol").Drifted)

	// The same volume again: unchanged; a new context: updated in place.
	must.Eq(t, map[string]string{"volume data": structs.ReleaseChangeUnchanged}, changeActions(apply("/a")))
	must.Eq(t, map[string]string{"volume data": structs.ReleaseChangeUpdate}, changeActions(apply("/b")))
	must.Eq(t, map[string]string{"share": "/b"}, c.volume("data").Context)
	must.Eq(t, vol.CreateIndex, c.volume("data").CreateIndex)
	must.False(t, c.drift("default", "vol").Drifted)

	// What the servers set (the plugin's health, the topologies) is no
	// drift; a context changed by hand is.
	byHand := c.volume("data").Copy()
	byHand.Context = map[string]string{"share": "/by-hand"}
	c.registerVolume(byHand)
	drift := c.drift("default", "vol")
	must.True(t, drift.Drifted)
	must.Eq(t, "modified", drift.Resources[0].Reason)

	// Uninstalled: deregistered.
	_, err := c.uninstall("default", "vol", structs.ReleasePropagationBackground)
	must.NoError(t, err)
	must.Nil(t, c.volume("data"))
}

// The secrets of a volume are write-only: applied, never in a revision, a
// plan or the status; a volume without secrets in the request keeps those it
// has; a change of them is drift, through the keyed hash.
func TestRelease_VolumeSecrets(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	c.registerVolumePlugin(900)

	const secret, rotated = "first-s3cret", "second-s3cret"
	apply := func(res *structs.ReleaseResource, secrets structs.CSISecrets, dryRun bool) *structs.ReleaseApplyResponse {
		t.Helper()
		req := &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "vol"}, Resources: []*structs.ReleaseResource{res}, DryRun: dryRun,
		}
		if secrets != nil {
			req.VolumeSecrets = []*structs.ReleaseVolumeSecret{{ID: "data", Secrets: secrets}}
		}
		resp, err := c.apply("default", "vol", req)
		must.NoError(t, err)
		data, err := json.Marshal(resp)
		must.NoError(t, err)
		must.StrNotContains(t, string(data), secret)
		must.StrNotContains(t, string(data), rotated)
		return resp
	}
	stored := func() structs.CSISecrets {
		t.Helper()
		return c.volume("data").Secrets
	}

	plan := apply(testReleaseVolume("data", "/a"), structs.CSISecrets{"password": secret}, true)
	must.Eq(t, map[string]string{"volume data": structs.ReleaseChangeCreate}, changeActions(plan))
	apply(testReleaseVolume("data", "/a"), structs.CSISecrets{"password": secret}, false)
	must.Eq(t, structs.CSISecrets{"password": secret}, stored())
	must.False(t, c.releaseLeaks("default", "vol", secret))
	must.False(t, c.drift("default", "vol").Drifted)

	// Without secrets the volume keeps its own: unchanged, planned and
	// applied; a change of another field keeps them too.
	must.Eq(t, map[string]string{"volume data": structs.ReleaseChangeUnchanged},
		changeActions(apply(testReleaseVolume("data", "/a"), nil, true)))
	must.Eq(t, map[string]string{"volume data": structs.ReleaseChangeUnchanged},
		changeActions(apply(testReleaseVolume("data", "/a"), nil, false)))
	must.Eq(t, map[string]string{"volume data": structs.ReleaseChangeUpdate},
		changeActions(apply(testReleaseVolume("data", "/b"), nil, false)))
	must.Eq(t, structs.CSISecrets{"password": secret}, stored())

	// The same secrets are no change; others are.
	must.Eq(t, map[string]string{"volume data": structs.ReleaseChangeUnchanged},
		changeActions(apply(testReleaseVolume("data", "/b"), structs.CSISecrets{"password": secret}, true)))
	must.Eq(t, map[string]string{"volume data": structs.ReleaseChangeUpdate},
		changeActions(apply(testReleaseVolume("data", "/b"), structs.CSISecrets{"password": rotated}, false)))
	must.Eq(t, structs.CSISecrets{"password": rotated}, stored())
	must.False(t, c.releaseLeaks("default", "vol", rotated))
	must.False(t, c.drift("default", "vol").Drifted)

	// Secrets in the volume itself are taken as those of the request:
	// applied, not stored.
	inline := testReleaseVolume("data", "/b")
	inline.Volume.Secrets = structs.CSISecrets{"password": secret}
	apply(inline, nil, false)
	must.Eq(t, structs.CSISecrets{"password": secret}, stored())
	must.False(t, c.releaseLeaks("default", "vol", secret))

	// Secrets changed by hand are drift.
	byHand := c.volume("data").Copy()
	byHand.Secrets = structs.CSISecrets{"password": "by-hand"}
	c.registerVolume(byHand)
	drift := c.drift("default", "vol")
	must.True(t, drift.Drifted)
	must.Eq(t, "modified", drift.Resources[0].Reason)

	// A rollback has no secrets to apply: the volume keeps its own.
	_, err := c.rollback("default", "vol", 1)
	must.NoError(t, err)
	must.Eq(t, structs.CSISecrets{"password": "by-hand"}, stored())
	must.Eq(t, map[string]string{"share": "/a"}, c.volume("data").Context)
	must.False(t, c.releaseLeaks("default", "vol", "by-hand"))

	// Secrets for a volume that is not a resource are refused.
	_, err = c.apply("default", "vol", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "vol"}, Resources: []*structs.ReleaseResource{testReleaseVolume("data", "/a")},
		VolumeSecrets: []*structs.ReleaseVolumeSecret{{ID: "other", Secrets: structs.CSISecrets{"a": "b"}}},
	})
	must.ErrorContains(t, err, "not a volume of the module")
}

// A volume registered already becomes the release's when the request takes
// it over, updated in place, and the apply is refused without; one another
// release owns is not taken unless the request takes it over either.
func TestRelease_VolumeAdoptedAndOwned(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	c.registerVolumePlugin(900)

	byHand := testReleaseVolume("data", "/by-hand").Volume
	c.registerVolume(byHand)
	created := c.volume("data").CreateIndex

	_, err := c.apply("default", "first", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "vol"}, Resources: []*structs.ReleaseResource{testReleaseVolume("data", "/a")},
	})
	must.ErrorContains(t, err, "volume data in namespace default exists and no release owns it")
	resp, err := c.apply("default", "first", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "vol"}, Resources: []*structs.ReleaseResource{testReleaseVolume("data", "/a")},
		TakeOwnership: true,
	})
	must.NoError(t, err)
	must.Eq(t, map[string]string{"volume data": structs.ReleaseChangeUpdate}, changeActions(resp))
	must.Eq(t, created, c.volume("data").CreateIndex)
	must.Eq(t, map[string]string{"share": "/a"}, c.volume("data").Context)

	_, err = c.apply("default", "second", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "other"}, Resources: []*structs.ReleaseResource{testReleaseVolume("data", "/a")},
	})
	must.ErrorContains(t, err, "belong to other releases")
	_, err = c.apply("default", "second", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "other"}, Resources: []*structs.ReleaseResource{testReleaseVolume("data", "/a")},
		TakeOwnership: true,
	})
	must.NoError(t, err)
	must.Len(t, 0, c.get("default", "first").Status.Resources)
	must.Len(t, 1, c.get("default", "second").Status.Resources)
}

// A plan checks a volume as the register would: a volume without an
// external ID (a release never creates one), a plugin that is not
// registered, what can't change of a registered volume.
func TestRelease_PlanValidatesVolume(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	plan := func(res *structs.ReleaseResource) string {
		t.Helper()
		resp, err := c.apply("default", "vol", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "vol"}, Resources: []*structs.ReleaseResource{res}, DryRun: true,
		})
		must.NoError(t, err)
		must.Len(t, 1, resp.Changes)
		return resp.Changes[0].Error
	}

	// The plugin job runs in another release, before.
	must.StrContains(t, plan(testReleaseVolume("data", "/a")),
		`the CSI plugin "hostpath" of the volume "data" is not registered`)
	_, err := c.apply("default", "vol", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "vol"}, Resources: []*structs.ReleaseResource{testReleaseVolume("data", "/a")},
	})
	must.ErrorContains(t, err, "is not registered")
	must.Nil(t, c.volume("data"))

	c.registerVolumePlugin(900)
	must.Eq(t, "", plan(testReleaseVolume("data", "/a")))

	noExternal := testReleaseVolume("data", "/a")
	noExternal.Volume.ExternalID = ""
	must.StrContains(t, plan(noExternal), "only registers a volume that exists in its storage already")

	noCapability := testReleaseVolume("data", "/a")
	noCapability.Volume.RequestedCapabilities = nil
	must.StrContains(t, plan(noCapability), "must include at least one capability block")

	_, err = c.apply("default", "vol", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "vol"}, Resources: []*structs.ReleaseResource{testReleaseVolume("data", "/a")},
	})
	must.NoError(t, err)
	otherParams := testReleaseVolume("data", "/a")
	otherParams.Volume.Parameters = map[string]string{"pool": "slow"}
	must.StrContains(t, plan(otherParams), "volume parameters cannot be updated")
}

// A volume that allocations claim is not deregistered: the deletion is
// never forced, the operation fails with the refusal of the endpoint and
// the release keeps the volume.
func TestRelease_VolumeInUseKept(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	c.registerVolumePlugin(900)
	store := c.srv.State()

	_, err := c.apply("default", "vol", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "vol"}, Resources: []*structs.ReleaseResource{testReleaseVolume("data", "/a")},
	})
	must.NoError(t, err)

	alloc := mock.BatchAlloc()
	alloc.ClientStatus = structs.AllocClientStatusRunning
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 2000, []*structs.Allocation{alloc}))
	must.NoError(t, store.CSIVolumeClaim(2001, "default", "data", &structs.CSIVolumeClaim{
		AllocationID: alloc.ID, NodeID: alloc.NodeID, Mode: structs.CSIVolumeClaimRead,
		AccessMode: structs.CSIVolumeAccessModeMultiNodeMultiWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
		State: structs.CSIVolumeClaimStateTaken,
	}))
	must.True(t, c.volume("data").InUse())

	// An upgrade without the volume fails, and keeps it.
	_, err = c.apply("default", "vol", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "vol"}, Atomic: pointer.Of(false),
	})
	must.ErrorContains(t, err, "volume in use")
	must.NotNil(t, c.volume("data"))
	refs := c.get("default", "vol").Status.Resources
	must.Len(t, 1, refs)
	must.Eq(t, structs.ReleaseResourceVolume, refs[0].Type)

	// So does an uninstall.
	_, err = c.uninstall("default", "vol", structs.ReleasePropagationBackground)
	must.ErrorContains(t, err, "volume in use")
	must.NotNil(t, c.volume("data"))
	must.Len(t, 1, c.get("default", "vol").Status.Resources)
}

// A volume needs what its endpoints check, not a management token:
// csi-write-volume in its namespace and plugin read to apply,
// csi-read-volume to plan.
func TestRelease_VolumeACL(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	c.registerVolumePlugin(900)
	store := c.srv.State()

	const release = `object "rigger.norca.io/Release" { capabilities = ["read", "write"] }`
	reader := mock.CreatePolicyAndToken(t, store, 1000, "vol-reader",
		`namespace "default" { capabilities = ["csi-read-volume"]
  `+release+` }`)
	noPlugin := mock.CreatePolicyAndToken(t, store, 1002, "vol-no-plugin",
		`namespace "default" { capabilities = ["csi-write-volume", "csi-read-volume"]
  `+release+` }`)
	writer := mock.CreatePolicyAndToken(t, store, 1004, "vol-writer",
		`namespace "default" { capabilities = ["csi-write-volume", "csi-read-volume"]
  `+release+` }
plugin { policy = "read" }`)
	apply := func(token string, dryRun bool) (*structs.ReleaseApplyResponse, error) {
		return c.applyAs(token, "default", "vol", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "vol"}, DryRun: dryRun, Atomic: pointer.Of(false),
			Resources: []*structs.ReleaseResource{testReleaseVolume("data", "/a")},
		})
	}

	resp, err := apply(reader.SecretID, true)
	must.NoError(t, err)
	must.Eq(t, structs.ReleaseChangeCreate, resp.Changes[0].Action)
	must.Eq(t, "the token may not write volume", resp.Changes[0].NotChecked)

	_, err = apply(reader.SecretID, false)
	must.ErrorContains(t, err, "Permission denied")
	_, err = apply(noPlugin.SecretID, false)
	must.ErrorContains(t, err, "Permission denied")
	must.Nil(t, c.volume("data"))

	_, err = apply(writer.SecretID, false)
	must.NoError(t, err)
	must.NotNil(t, c.volume("data"))
}

// A volume is written with check-and-set where the release asks for one,
// as its endpoint has one.
func TestRelease_ApplyResourceAtVolume(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	c.registerVolumePlugin(900)
	op, cancel, err := c.srv.releases.newOp(nil, c.token, "default", "vol", 0)
	must.NoError(t, err)
	defer cancel()

	volume := func(share string) *structs.ReleaseResource {
		res := testReleaseVolume("data", share)
		res.Volume.Namespace = "default"
		return res
	}
	var absent uint64
	written, err := op.applyResourceAt(volume("/a"), &absent)
	must.NoError(t, err)
	stored := c.volume("data")
	must.Eq(t, stored.ModifyIndex, written.index)
	_, err = op.applyResourceAt(volume("/b"), &absent)
	must.ErrorIs(t, err, errReleaseResourceChanged)
	_, err = op.applyResourceAt(volume("/b"), &stored.ModifyIndex)
	must.NoError(t, err)
	must.Eq(t, map[string]string{"share": "/b"}, c.volume("data").Context)
}
