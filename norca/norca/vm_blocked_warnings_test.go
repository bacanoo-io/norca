// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/admission"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// blockVMImages writes a source without images that only the namespace "secret" can
// use, and that blocks the digests. It returns the warnings.
func (c *certTest) blockVMImages(digests ...string) []string {
	c.t.Helper()
	return c.applyVMStore("security", false, func(spec map[string]any) {
		delete(spec, "image")
		spec["namespaces"] = []any{"secret"}
		setBlocked(digests...)(spec)
	})
}

func setBlocked(digests ...string) func(spec map[string]any) {
	return func(spec map[string]any) {
		blocked := []any{}
		for _, digest := range digests {
			blocked = append(blocked, digest)
		}
		spec["blocked"] = blocked
	}
}

func (c *certTest) applyVMStore(name string, dryRun bool, change func(spec map[string]any)) []string {
	c.t.Helper()
	var resp structs.CustomObjectWriteResponse
	must.NoError(c.t, c.s.RPC("CustomObject.Apply", &structs.CustomObjectApplyRequest{
		Object: vmStoreObject(name, change), DryRun: dryRun, WriteRequest: c.write("default"),
	}, &resp))
	return resp.Warnings
}

func batchVMJob(change func(job *structs.Job)) *structs.Job {
	job := vmJob(nil)
	job.Type = structs.JobTypeBatch
	job.TaskGroups[0].Update, job.TaskGroups[0].Migrate = nil, nil
	change(job)
	return job
}

func periodicVMJob(spec string) *structs.Job {
	return batchVMJob(func(job *structs.Job) {
		job.Periodic = &structs.PeriodicConfig{Enabled: true, SpecType: structs.PeriodicSpecCron, Spec: spec}
	})
}

// The warnings of a webhook that reviews the deletion stay, and a deletion that the servers try
// again has each warning once.
func TestBlockedVMImage_WarningsWithAWebhook(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()
	c.blockVMImages(testVMImageDigest)

	var ws *testWebhookServer
	ws = newTestWebhookServer(t, func(string, *admission.ReviewRequest) *admission.ReviewResponse {
		if ws.count() == 1 { // a write between the review and the deletion
			c.applyVMStore("security", false, func(spec map[string]any) {
				delete(spec, "image")
				setBlocked(testVMImageDigest)(spec)
			})
		}
		return &admission.ReviewResponse{Allowed: true, Warnings: []string{"from the webhook"}}
	})
	stored, err := c.s.State().ObjectKindByName(nil, structs.VMGroup, structs.VMStoreKind)
	must.NoError(t, err)
	kind := stored.Copy()
	webhook := &structs.ObjectKindWebhook{Name: "review", URL: ws.URL, CACert: ws.caPEM(), Timeout: 5 * time.Second,
		Operations: []string{structs.ObjectWebhookOperationDelete}}
	webhook.Approval = &structs.ObjectKindWebhookApproval{Digest: webhook.Digest()}
	kind.Webhooks = []*structs.ObjectKindWebhook{webhook}
	index, err := c.s.State().LatestIndex()
	must.NoError(t, err)
	must.NoError(t, c.s.State().UpsertObjectKind(structs.MsgTypeTestSetup, index+1, kind))

	resp, err := c.deleteReply(structs.VMGroup, structs.VMStoreKind, "security", "", false)
	must.NoError(t, err)
	must.Eq(t, 2, ws.count())
	must.Len(t, 2, resp.Warnings, must.Sprint(resp.Warnings))
	must.StrContains(t, resp.Warnings[0], "from the webhook")
	must.StrHasPrefix(t, "nothing blocks these digests any more", resp.Warnings[1])
}

// Whoever writes a source reads what the change does to the images, the VMs and the
// jobs. No answer names an allocation or a job.
func TestBlockedVMImage_Warnings(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	const (
		ownImage = "no VM starts from these images of the source, because they are blocked: debian-13"
		notEnded = "allocations that have not ended with a digest that is blocked now: %d."
		waiting  = "periodic, parameterized and stopped jobs with a digest that is blocked now: %d."
		free     = "nothing blocks these digests any more, so VMs start from them again: "
	)
	mustWarn := func(got []string, want ...string) {
		t.Helper()
		must.Len(t, len(want), got, must.Sprint(got))
		for i, text := range want {
			must.StrHasPrefix(t, text, got[i])
		}
	}
	none := func(spec map[string]any) { spec["default"] = true }
	blocked := func(digests ...string) func(map[string]any) {
		return func(spec map[string]any) { none(spec); setBlocked(digests...)(spec) }
	}

	service, stopped, periodic := vmJob(nil), vmJob(nil), periodicVMJob("0 0 1 1 *")
	parameterized := batchVMJob(func(job *structs.Job) { job.ParameterizedJob = &structs.ParameterizedJobConfig{} })
	for _, job := range []*structs.Job{service, stopped, periodic, parameterized} {
		_, err := c.registerVMJob(job)
		must.NoError(t, err)
	}
	must.NoError(t, c.callJob("Deregister", &structs.JobDeregisterRequest{JobID: stopped.ID, WriteRequest: c.write("default")}, &structs.JobDeregisterResponse{}))
	// An instance that was stopped does not start again, so it does not count.
	child := c.storedJob(parameterized).Copy()
	child.ID, child.ParentID, child.Dispatched, child.Stop = child.ID+"/dispatch-1", child.ID, true, true
	must.NoError(t, c.s.State().UpsertJob(structs.MsgTypeTestSetup, 1999, nil, child))
	node := c.vmNode()
	for _, status := range []string{structs.AllocClientStatusRunning, structs.AllocClientStatusRunning, structs.AllocClientStatusPending,
		structs.AllocClientStatusUnknown, structs.AllocClientStatusFailed, structs.AllocClientStatusComplete, structs.AllocClientStatusLost} {
		c.vmAlloc(service, node, func(a *structs.Allocation) { a.ClientStatus = status })
	}
	other := mock.Alloc()
	other.ClientStatus = structs.AllocClientStatusRunning
	must.NoError(t, c.s.State().UpsertAllocs(structs.MsgTypeTestSetup, 2002, []*structs.Allocation{other}))

	mustWarn(c.applyVMStore("company", false, none))
	mustWarn(c.applyVMStore("company", false, blocked(testVMImageDigest2)))
	all := []string{ownImage, fmt.Sprintf(notEnded, 4), fmt.Sprintf(waiting, 3)}
	mustWarn(c.applyVMStore("company", true, blocked(testVMImageDigest2, testVMImageDigest)), all...)
	mustWarn(c.applyVMStore("company", false, blocked(testVMImageDigest2, testVMImageDigest)), all...)
	mustWarn(c.applyVMStore("company", false, blocked(testVMImageDigest, testVMImageDigest2)), ownImage) // nothing is new

	// Another source blocks the digest too: that changes nothing now, and nothing when one of
	// the two goes.
	mustWarn(c.blockVMImages(testVMImageDigest))
	mustWarn(c.applyVMStore("company", false, none), ownImage, free+testVMImageDigest2)
	mustWarn(c.applyVMStore("company", false, blocked(testVMImageDigest)), ownImage)
	resp, err := c.deleteReply(structs.VMGroup, structs.VMStoreKind, "company", "", false)
	must.NoError(t, err)
	mustWarn(resp.Warnings)
	for _, dryRun := range []bool{true, false} {
		resp, err = c.deleteReply(structs.VMGroup, structs.VMStoreKind, "security", "", dryRun)
		must.NoError(t, err)
		mustWarn(resp.Warnings, free+testVMImageDigest)
	}

	// The list goes when the object does, not when it is marked.
	c.blockVMImages(testVMImageDigest)
	finalizers := func(add, remove []string) {
		t.Helper()
		must.NoError(t, c.s.RPC("CustomObject.UpdateFinalizers", &structs.CustomObjectFinalizersRequest{Group: structs.VMGroup,
			Kind: structs.VMStoreKind, Name: "security", Add: add, Remove: remove, WriteRequest: c.write("default")}, &structs.CustomObjectWriteResponse{}))
	}
	keep := []string{"example.com/keep"}
	finalizers(keep, nil)
	for _, dryRun := range []bool{true, false} {
		resp, err = c.deleteReply(structs.VMGroup, structs.VMStoreKind, "security", "", dryRun)
		must.NoError(t, err)
		must.True(t, resp.Object.Deleting())
		mustWarn(resp.Warnings, "as soon as the VMStore is gone, nothing blocks these digests, so VMs start from them again: "+testVMImageDigest)
	}
	_, err = c.registerVMJob(vmJob(func(tg *structs.TaskGroup, task *structs.Task) {
		task.Config["image"], task.Config["image_digest"] = "company/debian-13", testVMImageDigest
	}))
	must.Error(t, err)
	finalizers(nil, keep)

	// Long lists are cut.
	var many []string
	for i := range 7 {
		many = append(many, fmt.Sprintf("sha256:%064x", i))
	}
	c.blockVMImages(many...)
	mustWarn(c.blockVMImages(many[6]), free+strings.Join(many[:5], ", ")+" and 1 more")
}

// The change of a list is an event of its source, with the list in it.
func TestBlockedVMImage_PublishesEvents(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmStoreTestServer(t)
	defer cleanup()
	next := c.subscribe(structs.TopicCustomObject, testVMStoreRef+"/security")

	c.blockVMImages(testVMImageDigest)
	event := next(structs.TypeCustomObjectUpserted)
	must.Eq(t, []string{testVMImageDigest}, structs.BlockedVMImages(event.Payload.(*structs.CustomObjectEvent).Object))
	c.blockVMImages(testVMImageDigest, testVMImageDigest2)
	must.Len(t, 2, structs.BlockedVMImages(next(structs.TypeCustomObjectUpserted).Payload.(*structs.CustomObjectEvent).Object))
	c.deleteVMStore("security")
	next(structs.TypeCustomObjectDeleted)
}

// subscribe returns what waits for the next event of a type about the key.
func (c *certTest) subscribe(topic structs.Topic, key string) func(eventType string) structs.Event {
	c.t.Helper()
	broker, err := c.s.State().EventBroker()
	must.NoError(c.t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Namespace: structs.AllNamespacesSentinel, Topics: map[structs.Topic][]string{topic: {key}},
	})
	must.NoError(c.t, err)
	c.t.Cleanup(sub.Unsubscribe)
	return func(eventType string) structs.Event {
		c.t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		for {
			events, err := sub.Next(ctx)
			must.NoError(c.t, err, must.Sprint(eventType))
			for _, event := range events.Events {
				if event.Type == eventType {
					return event
				}
			}
		}
	}
}
