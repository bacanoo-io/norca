// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

const (
	blockedByCompany = `the image "company/debian-13" is blocked by the administrator (VMStore "company")`
	blockedBySomeone = `the image "company/debian-13" is blocked by an administrator`
)

func (c *certTest) scaleVMJob(job *structs.Job, count int64) error {
	return c.callJob("Scale", &structs.JobScaleRequest{JobID: job.ID, Count: pointer.Of(count),
		Target: map[string]string{structs.ScalingTargetGroup: "vm"}, WriteRequest: c.write(job.Namespace)}, &structs.JobRegisterResponse{})
}

// Every way to a new version, count or instance of a job ends with the same text. The
// source is named only to a namespace that can use it.
func TestBlockedVMImage_EverySubmission(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	parameterized := batchVMJob(func(job *structs.Job) { job.ParameterizedJob = &structs.ParameterizedJobConfig{} })
	periodic, scaled, reverted, stopped := periodicVMJob("0 0 1 1 *"), vmJob(nil), vmJob(nil), vmJob(nil)
	jobs := []*structs.Job{parameterized, periodic, scaled, reverted, stopped}
	for _, job := range jobs {
		_, err := c.registerVMJob(job)
		must.NoError(t, err)
	}
	var stoppedResp structs.JobDeregisterResponse
	must.NoError(t, c.callJob("Deregister", &structs.JobDeregisterRequest{JobID: stopped.ID, WriteRequest: c.write("default")}, &stoppedResp))
	c.writeVMStore("company", setVMImage(testVMImageDigest2))
	_, err := c.registerVMJob(reverted)
	must.NoError(t, err)
	c.writeVMStore("company", setVMImage(testVMImageDigest))

	plan := func(job *structs.Job) error {
		return c.callJob("Plan", &structs.JobPlanRequest{Job: job, Diff: true, WriteRequest: c.write("default")}, &structs.JobPlanResponse{})
	}
	withDigest := func() *structs.Job {
		return vmJob(func(_ *structs.TaskGroup, task *structs.Task) {
			task.Config["image"], task.Config["image_digest"] = "company/debian-13", testVMImageDigest
		})
	}
	ways := map[string]func() error{
		"register by name":    func() error { _, err := c.registerVMJob(vmJob(nil)); return err },
		"register by digest":  func() error { _, err := c.registerVMJob(withDigest()); return err },
		"register a stopped":  func() error { _, err := c.registerVMJob(stopped); return err },
		"register a periodic": func() error { _, err := c.registerVMJob(periodicVMJob("0 0 1 1 *")); return err },
		"plan by name":        func() error { return plan(vmJob(nil)) },
		"plan by digest":      func() error { return plan(withDigest()) },
		"revert":              func() error { _, err := c.revertJob(reverted, 0); return err },
		"scale":               func() error { return c.scaleVMJob(scaled, 2) },
		"dispatch": func() error {
			return c.callJob("Dispatch", &structs.JobDispatchRequest{JobID: parameterized.ID, WriteRequest: c.write("default")}, &structs.JobDispatchResponse{})
		},
		"launch of a periodic": func() error {
			return c.s.RPC("Periodic.Force", &structs.PeriodicForceRequest{JobID: periodic.ID, WriteRequest: c.write("default")}, &structs.PeriodicForceResponse{})
		},
	}

	index := func() uint64 {
		index, err := c.s.State().Index("jobs")
		must.NoError(t, err)
		return index
	}
	mustRefuse := func(want string) {
		t.Helper()
		before := index()
		for name, way := range ways {
			err := way()
			must.Eq(t, 400, errCode(t, err), must.Sprint(name))
			must.ErrorContains(t, err, `group "vm", task "vm": `+want, must.Sprint(name))
			must.StrNotContains(t, err.Error(), "security", must.Sprint(name))
		}
		must.Eq(t, before, index())
	}
	c.blockVMImages(testVMImageDigest2, testVMImageDigest)
	mustRefuse(blockedBySomeone)
	c.applyVMStore("company", false, func(spec map[string]any) {
		spec["default"] = true
		setBlocked(testVMImageDigest)(spec)
	})
	mustRefuse(blockedByCompany)

	// A source that is gone blocks nothing.
	c.deleteVMStore("security")
	c.writeVMStore("company", func(spec map[string]any) { spec["default"] = true })
	for name, way := range ways {
		must.NoError(t, way(), must.Sprint(name))
	}
}

// A job that Job.Register would refuse because of a blocked image is not valid, with the
// same text. One that starts no VM is.
func TestBlockedVMImage_Validate(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	running := vmJob(func(tg *structs.TaskGroup, _ *structs.Task) {
		tg.Count = 2
		tg.Scaling = &structs.ScalingPolicy{Type: structs.ScalingPolicyTypeHorizontal, Min: 1, Max: 9, Enabled: true}
	})
	_, err := c.registerVMJob(running)
	must.NoError(t, err)
	must.NoError(t, c.scaleVMJob(running, 1))
	c.blockVMImages(testVMImageDigest)

	resp := c.validateJob(vmJob(nil))
	must.Eq(t, []string{`group "vm", task "vm": ` + blockedBySomeone}, resp.ValidationErrors)
	must.StrContains(t, resp.Error, blockedBySomeone)

	// Together with what else is wrong.
	resp = c.validateJob(vmJob(func(_ *structs.TaskGroup, task *structs.Task) { task.User = "x" }))
	must.Len(t, 2, resp.ValidationErrors)
	must.StrContains(t, resp.Error, blockedBySomeone)

	// A job that is wrong cannot be compared with the stored one.
	wrong := vmJob(func(_ *structs.TaskGroup, task *structs.Task) { task.LogConfig = nil })
	wrong.ID = running.ID
	resp = c.validateJob(wrong)
	must.StrContains(t, resp.Error, "Missing Log Config")
	must.StrNotContains(t, resp.Error, "blocked")

	// It keeps the count that the scaling policy has set, which is less than that of the file.
	must.Eq(t, "", c.validateJob(running).Error)
	running.TaskGroups[0].Scaling = nil
	must.StrContains(t, c.validateJob(running).Error, blockedBySomeone)
}

// What starts no VM passes: a VM that runs goes on, and its job can get smaller.
func TestBlockedVMImage_OnlyWhatStartsVMs(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	type change = func(job *structs.Job)
	group := func(f func(tg *structs.TaskGroup)) change { return func(job *structs.Job) { f(job.TaskGroups[0]) } }
	count := func(n int) change { return group(func(tg *structs.TaskGroup) { tg.Count = n }) }
	for _, tc := range []struct {
		name    string
		change  change
		refused bool
	}{
		{"nothing", func(*structs.Job) {}, false},
		{"a lower count", count(2), false},
		{"count 0", count(0), false},
		{"count 0 and a new config", group(func(tg *structs.TaskGroup) { tg.Count, tg.Tasks[0].Config["vcpus"] = 0, 4 }), false},
		{"stop", func(job *structs.Job) { job.Stop = true }, false},
		{"stop and a new config", func(job *structs.Job) { job.Stop, job.TaskGroups[0].Tasks[0].Config["vcpus"] = true, 4 }, false},
		{"another group", func(job *structs.Job) {
			job.TaskGroups[1].Count = 3
			job.TaskGroups[1].Tasks[0].Env = map[string]string{"a": "b"}
		}, false},
		{"without the group", func(job *structs.Job) { job.TaskGroups = job.TaskGroups[1:] }, false},
		{"the priority", func(job *structs.Job) { job.Priority++ }, false},
		{"a tag of a service", group(func(tg *structs.TaskGroup) { tg.Services[0].Tags = []string{"a"} }), false},

		{"a higher count", count(4), true},
		{"a new config", group(func(tg *structs.TaskGroup) { tg.Tasks[0].Config["vcpus"] = 4 }), true},
		{"a lower count and a new config", group(func(tg *structs.TaskGroup) { tg.Count, tg.Tasks[0].Config["vcpus"] = 1, 4 }), true},
		{"meta of the job", func(job *structs.Job) { job.Meta = map[string]string{"a": "b"} }, true},
		{"another data center", func(job *structs.Job) { job.Datacenters = []string{"dc2"} }, true},
		{"another node pool", func(job *structs.Job) { job.NodePool = structs.NodePoolAll }, true},
		{"a constraint of the job", func(job *structs.Job) {
			job.Constraints = append(job.Constraints, &structs.Constraint{LTarget: "${node.class}", RTarget: "a", Operand: "="})
		}, true},
		{"a constraint of the group", group(func(tg *structs.TaskGroup) {
			tg.Constraints = append(tg.Constraints, &structs.Constraint{LTarget: "${node.class}", RTarget: "a", Operand: "="})
		}), true},
		{"a constraint of the task", group(func(tg *structs.TaskGroup) {
			tg.Tasks[0].Constraints = []*structs.Constraint{{LTarget: "${node.class}", RTarget: "a", Operand: "="}}
		}), true},
		{"another name of the group", group(func(tg *structs.TaskGroup) { tg.Name = "machine" }), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &certTest{t: t, s: c.s, token: c.token}
			job := vmJob(func(tg *structs.TaskGroup, _ *structs.Task) { tg.Count = 3 })
			other := mock.Job().TaskGroups[0]
			other.Networks, other.Services, other.Tasks[0].Services = nil, nil, nil
			job.TaskGroups = append(job.TaskGroups, other)
			_, err := c.registerVMJob(job)
			must.NoError(t, err)
			c.blockVMImages(testVMImageDigest)
			defer c.deleteVMStore("security")

			changed := job.Copy()
			tc.change(changed)
			_, err = c.registerVMJob(changed)
			if tc.refused {
				must.ErrorContains(t, err, blockedBySomeone)
				return
			}
			must.NoError(t, err)
			must.Eq(t, changed.Stop, c.storedJob(job).Stop)
			must.Eq(t, len(changed.TaskGroups), len(c.storedJob(job).TaskGroups))
		})
	}

	job := vmJob(func(tg *structs.TaskGroup, _ *structs.Task) { tg.Count = 3 })
	batch := batchVMJob(func(*structs.Job) {})
	for _, job := range []*structs.Job{job, batch} {
		_, err := c.registerVMJob(job)
		must.NoError(t, err)
	}
	c.blockVMImages(testVMImageDigest)
	must.NoError(t, c.scaleVMJob(job, 2))
	must.ErrorContains(t, c.scaleVMJob(job, 3), blockedBySomeone)
	must.NoError(t, c.scaleVMJob(job, 0))
	must.ErrorContains(t, c.scaleVMJob(job, 1), blockedBySomeone)
	must.NoError(t, c.callJob("Deregister", &structs.JobDeregisterRequest{JobID: job.ID, WriteRequest: c.write("default")}, &structs.JobDeregisterResponse{}))

	// The same batch job again changes nothing, but a rerun starts its work again.
	_, err := c.registerVMJob(batch)
	must.NoError(t, err)
	rerun := &structs.JobRegisterRequest{Job: batch, Rerun: true, WriteRequest: c.write("default")}
	must.ErrorContains(t, c.callJob("Register", rerun, &structs.JobRegisterResponse{}), blockedBySomeone)
	must.ErrorContains(t, c.callJob("Plan", &structs.JobPlanRequest{Job: batch, Rerun: true, WriteRequest: c.write("default")},
		&structs.JobPlanResponse{}), blockedBySomeone)
}

// The launch of a periodic job with a blocked image is skipped, and an event says why.
// A new leader does not make up for it, and it leads although the job cannot start.
func TestBlockedVMImage_PeriodicLaunch(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := vmJobServer(t)
	defer cleanup()

	job := periodicVMJob("0 0 1 1 *")
	_, err := c.registerVMJob(job)
	must.NoError(t, err)
	c.blockVMImages(testVMImageDigest)
	next := c.subscribe(structs.TopicJob, job.ID)
	mustSkip := func(launch time.Time) {
		t.Helper()
		payload := next(structs.TypePeriodicLaunchSkipped).Payload.(*structs.JobEvent)
		must.StrContains(t, payload.SkipReason, blockedBySomeone)
		if !launch.IsZero() {
			must.Eq(t, launch.Unix(), payload.SkippedLaunch.Unix())
		}
		last, err := c.s.State().PeriodicLaunchByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		must.True(t, last.Launch.Equal(*payload.SkippedLaunch))
	}
	children := func() int {
		iter, err := c.s.State().JobsByIDPrefix(nil, job.Namespace, job.ID+structs.PeriodicLaunchSuffix)
		must.NoError(t, err)
		n := 0
		for iter.Next() != nil {
			n++
		}
		return n
	}

	launch := time.Now().Add(time.Minute)
	dispatch := func() { c.s.periodicDispatcher.dispatch(c.s.periodicDispatcher.Tracked()[0], launch) }
	dispatch()
	mustSkip(launch)

	// The job was due while there was no leader
	must.NoError(t, c.s.State().UpsertPeriodicLaunch(3000, &structs.PeriodicLaunch{ID: job.ID, Namespace: job.Namespace, Launch: time.Now().AddDate(-2, 0, 0)}))
	must.NoError(t, c.s.restorePeriodicDispatcher())
	mustSkip(time.Time{})
	must.Eq(t, 0, children())

	c.deleteVMStore("security")
	dispatch()
	must.Eq(t, 1, children())
}

// A failed deployment does not bring back a version with a blocked image. It ends as
// failed, and its description, which is in its event, says why.
func TestBlockedVMImage_AutomaticRevert(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name    string
		blocked string
		refused bool
	}{
		{"the stable version", testVMImageDigest, true},
		{"the failed version", testVMImageDigest2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			c, cleanup := vmJobServer(t)
			defer cleanup()

			job := vmJob(func(tg *structs.TaskGroup, _ *structs.Task) {
				tg.Update = structs.DefaultUpdateStrategy.Copy()
				tg.Update.AutoRevert = true
			})
			_, err := c.registerVMJob(job)
			must.NoError(t, err)
			must.NoError(t, c.callJob("Stable", &structs.JobStabilityRequest{JobID: job.ID, JobVersion: 0, Stable: true,
				WriteRequest: c.write("default")}, &structs.JobStabilityResponse{}))
			c.writeVMStore("company", setVMImage(testVMImageDigest2))
			_, err = c.registerVMJob(job)
			must.NoError(t, err)

			stored := c.storedJob(job)
			d := structs.NewDeployment(stored, 50)
			d.TaskGroups["vm"] = &structs.DeploymentState{AutoRevert: true, DesiredTotal: 1}
			c.blockVMImages(tc.blocked)
			must.NoError(t, c.s.State().UpsertDeployment(3000, d))
			next := c.subscribe(structs.TopicDeployment, d.ID)

			var resp structs.DeploymentUpdateResponse
			must.NoError(t, c.s.RPC("Deployment.Fail", &structs.DeploymentFailRequest{DeploymentID: d.ID, WriteRequest: c.write("default")}, &resp))
			failed := next(structs.TypeDeploymentUpdate).Payload.(*structs.DeploymentEvent).Deployment
			must.Eq(t, structs.DeploymentStatusFailed, failed.Status)
			if tc.refused {
				must.StrContains(t, failed.StatusDescription, "not rolling back to stable job version 0: group \"vm\", task \"vm\": "+blockedBySomeone)
				must.Nil(t, resp.RevertedJobVersion)
				must.Eq(t, 1, c.storedJob(job).Version)
				return
			}
			must.StrContains(t, failed.StatusDescription, "rolling back to job version 0")
			c.mustRunImage(job, 2, "company/debian-13", testVMImageDigest)
		})
	}
}
