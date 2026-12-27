// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/admission"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
)

// keptCountTest registers, plans and scales a job with one group.
type keptCountTest struct {
	t *testing.T
	s *Server

	// preserve and reset are the flags of the submissions.
	preserve, reset bool
}

func (k *keptCountTest) register(job *structs.Job) (*structs.JobRegisterResponse, error) {
	var resp structs.JobRegisterResponse
	err := msgpackrpc.CallWithCodec(rpcClient(k.t, k.s), "Job.Register", &structs.JobRegisterRequest{
		Job: job.Copy(), PreserveCounts: k.preserve, ResetCounts: k.reset,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	}, &resp)
	return &resp, err
}

func (k *keptCountTest) plan(job *structs.Job) (*structs.JobPlanResponse, error) {
	var resp structs.JobPlanResponse
	err := msgpackrpc.CallWithCodec(rpcClient(k.t, k.s), "Job.Plan", &structs.JobPlanRequest{
		Job: job.Copy(), PreserveCounts: k.preserve, ResetCounts: k.reset,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	}, &resp)
	return &resp, err
}

func (k *keptCountTest) scale(job *structs.Job, count int) (*structs.JobRegisterResponse, error) {
	var resp structs.JobRegisterResponse
	err := msgpackrpc.CallWithCodec(rpcClient(k.t, k.s), "Job.Scale", &structs.JobScaleRequest{
		JobID: job.ID, Target: map[string]string{structs.ScalingTargetGroup: job.TaskGroups[0].Name},
		Count:        pointer.Of(int64(count)),
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	}, &resp)
	return &resp, err
}

func (k *keptCountTest) stored(job *structs.Job) *structs.Job {
	stored, err := k.s.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(k.t, err)
	return stored
}

// goes registers a version that must be let through with a warning that has the
// texts, and the plan must say the same. It returns the warning.
func (k *keptCountTest) goes(job *structs.Job, count int, texts ...string) {
	k.t.Helper()
	plan, err := k.plan(job)
	must.NoError(k.t, err)
	resp, err := k.register(job)
	must.NoError(k.t, err)
	for _, text := range texts {
		must.StrContains(k.t, plan.Warnings, text)
		must.StrContains(k.t, resp.Warnings, text)
	}
	if len(texts) == 0 {
		for _, warnings := range []string{plan.Warnings, resp.Warnings} {
			must.StrNotContains(k.t, warnings, "violated")
			must.StrNotContains(k.t, warnings, "goes on")
		}
	}
	must.Eq(k.t, count, k.stored(job).TaskGroups[0].Count)
	must.Eq(k.t, job.TaskGroups[0].Tasks[0].Config["image"], k.stored(job).TaskGroups[0].Tasks[0].Config["image"])
}

// refused submits a version that must be refused with the status and the texts, by
// the plan too, and returns the error.
func (k *keptCountTest) refused(status int, job *structs.Job, texts ...string) string {
	k.t.Helper()
	version := k.stored(job).Version
	_, planErr := k.plan(job)
	_, err := k.register(job)
	for _, refusal := range []error{planErr, err} {
		code, _, _ := structs.CodeFromRPCCodedErr(refusal)
		must.Eq(k.t, status, code, must.Sprint(refusal))
		for _, text := range texts {
			must.ErrorContains(k.t, refusal, text)
		}
	}
	must.Eq(k.t, version, k.stored(job).Version)
	return err.Error()
}

// keptCountJob returns a job file with 2 allocations of 256 MB.
func keptCountJob(scaled bool) *structs.Job {
	job := mock.Job()
	tg := job.TaskGroups[0]
	tg.Count = 2
	tg.Tasks[0].Config["image"] = "app:1"
	tg.Tasks[0].Resources.MemoryMB = 256
	if scaled {
		tg.Scaling = &structs.ScalingPolicy{
			Type: structs.ScalingPolicyTypeHorizontal, Min: 1, Max: 100, Enabled: true, Policy: map[string]any{},
		}
	}
	return job
}

// withImage and withMemory return a new version of the job file.
func withImage(job *structs.Job, image string) *structs.Job {
	job = job.Copy()
	job.TaskGroups[0].Tasks[0].Config["image"] = image
	return job
}

func withMemory(job *structs.Job, mb int) *structs.Job {
	job = withImage(job, "app:more")
	job.TaskGroups[0].Tasks[0].Resources.MemoryMB = mb
	return job
}

// A job that was scaled up goes on working when a policy is tightened: it can be
// updated without being scaled down first, as long as it asks for no more.
func TestJobEndpoint_KeptCounts_Policy(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name          string
		scaled        bool
		origin, wayOf string
	}{
		{"preserve counts", false, "-preserve-counts", "without -preserve-counts"},
		{"scaling policy", true, "scaling policy", "with -reset-counts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, cleanup := admissionServer(t)
			defer cleanup()
			broker, err := s.State().EventBroker()
			must.NoError(t, err)
			sub, err := broker.Subscribe(&stream.SubscribeRequest{
				Topics: map[structs.Topic][]string{structs.TopicAdmissionPolicy: {"*"}}, Namespace: "*",
			})
			must.NoError(t, err)
			defer sub.Unsubscribe()

			k := &keptCountTest{t: t, s: s, preserve: !tc.scaled}
			job := keptCountJob(tc.scaled)
			_, err = k.register(job)
			must.NoError(t, err)
			_, err = k.scale(job, 40)
			must.NoError(t, err)

			upsertAdmissionPolicies(t, s,
				testAdmissionPolicy("few", nil, "deny", `job.TaskGroups.all(g, g.Count <= 30)`),
				testAdmissionPolicy("images", nil, "deny",
					`job.TaskGroups.all(g, g.Tasks.all(t, t.Config.image.startsWith("app:")))`))

			// A new image goes, with a warning that says why.
			k.goes(withImage(job, "app:2"), 40, "few violated", `with 40 allocations of group "web"`, "the job file says 2", tc.origin,
				"asks for no more than the running version")

			// More memory with the kept count is refused, with the ways out.
			more := withMemory(job, 512)
			msg := k.refused(http.StatusForbidden, more, `admission policy "few"`, "few violated", `"web"`, "40", "the job file says 2", tc.origin,
				"memory 512 MB instead of 256 MB", tc.wayOf, "change the policy")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			events, err := sub.Next(ctx)
			must.NoError(t, err)
			denied := events.Events[0]
			for denied.Type != structs.TypeJobAdmissionDenied {
				events, err = sub.Next(ctx)
				must.NoError(t, err)
				denied = events.Events[0]
			}
			payload := denied.Payload.(*structs.JobAdmissionDeniedEvent)
			must.Eq(t, "few", payload.Name)
			must.StrContains(t, payload.Message, "memory 512 MB instead of 256 MB")
			must.StrContains(t, msg, payload.Message[len(payload.Message)-40:])

			// A rule that the job breaks by itself refuses it in every case, and
			// the message names no other.
			msg = k.refused(http.StatusForbidden, withImage(job, "evil:1"), "images violated")
			must.StrNotContains(t, msg, "few violated")
			must.StrNotContains(t, msg, "Ways out")

			// The same submission goes with the count of the job file.
			file := &keptCountTest{t: t, s: s, reset: tc.scaled}
			file.goes(more, 2)

			// Scaling: up is refused, down never.
			_, err = k.scale(job, 31)
			must.ErrorContains(t, err, "few violated")
		})
	}
}

// Nobody knows whether a rule is met that can't be evaluated: it refuses the job,
// also when it can be evaluated with the count of the job file.
func TestJobEndpoint_KeptCounts_FailedRule(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := admissionServer(t)
	defer cleanup()
	k := &keptCountTest{t: t, s: s, preserve: true}
	job := keptCountJob(false)
	_, err := k.register(job)
	must.NoError(t, err)
	_, err = k.scale(job, 40)
	must.NoError(t, err)
	upsertAdmissionPolicies(t, s, testAdmissionPolicy("broken", nil, "deny",
		`job.TaskGroups.all(g, g.Count <= 30 || g.Missing == 1)`))
	k.refused(http.StatusForbidden, withImage(job, "app:2"), "failed to evaluate", "40", "the job file says 2", "without -preserve-counts")
}

// Scaling down helps to meet a policy, so none refuses it, also not when the new
// count is still too high.
func TestJobEndpoint_KeptCounts_ScaleDown(t *testing.T) {
	ci.Parallel(t)
	hook := newTestWebhook(t, func(req *admission.ReviewRequest) *admission.ReviewResponse {
		var job structs.Job
		_ = json.Unmarshal(req.Job, &job)
		if job.TaskGroups[0].Count == 33 {
			return &admission.ReviewResponse{Allowed: false, Message: "not 33"}
		}
		return &admission.ReviewResponse{Allowed: true}
	})
	s, cleanup := admissionServer(t, &config.AdmissionWebhookConfig{Name: "check", URL: hook.URL})
	defer cleanup()
	k := &keptCountTest{t: t, s: s}
	job := keptCountJob(false)
	job.TaskGroups[0].Count = 40
	_, err := k.register(job)
	must.NoError(t, err)
	upsertAdmissionPolicies(t, s, testAdmissionPolicy("few", nil, "deny", `job.TaskGroups.all(g, g.Count <= 30)`))

	resp, err := k.scale(job, 35)
	must.NoError(t, err)
	must.StrContains(t, resp.Warnings, "few violated")
	must.StrContains(t, resp.Warnings, "from 40 to 35")
	must.Eq(t, 35, k.stored(job).TaskGroups[0].Count)

	_, err = k.scale(job, 45)
	must.ErrorContains(t, err, "few violated")
	must.Eq(t, 35, k.stored(job).TaskGroups[0].Count)

	// A webhook decides itself, also here.
	_, err = k.scale(job, 33)
	must.ErrorContains(t, err, "not 33")
	must.Eq(t, 35, k.stored(job).TaskGroups[0].Count)

	resp, err = k.scale(job, 30)
	must.NoError(t, err)
	must.StrNotContains(t, resp.Warnings, "few violated")
}

// The validating webhooks see the counts that will be stored, and their answer is
// final. It says where the count comes from.
func TestJobEndpoint_KeptCounts_Webhook(t *testing.T) {
	ci.Parallel(t)
	hook := newTestWebhook(t, func(req *admission.ReviewRequest) *admission.ReviewResponse {
		var job structs.Job
		_ = json.Unmarshal(req.Job, &job)
		if job.TaskGroups[0].Count > 30 {
			return &admission.ReviewResponse{Allowed: false, Message: "more than 30 is too many"}
		}
		return &admission.ReviewResponse{Allowed: true}
	})
	s, cleanup := admissionServer(t, &config.AdmissionWebhookConfig{Name: "check", URL: hook.URL})
	defer cleanup()
	k := &keptCountTest{t: t, s: s, preserve: true}
	job := keptCountJob(false)
	_, err := k.register(job)
	must.NoError(t, err)

	store := s.fsm.State()
	index, err := store.LatestIndex()
	must.NoError(t, err)
	big := k.stored(job).Copy()
	big.TaskGroups[0].Count = 40
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, index+1, nil, big))

	k.refused(http.StatusForbidden, withImage(job, "app:2"), "more than 30 is too many", "40", "the job file says 2", "-preserve-counts")
}

// A count that the policy of the new version raises is asked for by the new
// version, and the allocations of a stopped job do not run.
func TestJobEndpoint_KeptCounts_NotRunning(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := admissionServer(t)
	defer cleanup()
	k := &keptCountTest{t: t, s: s}
	job := keptCountJob(true)
	_, err := k.register(job)
	must.NoError(t, err)
	_, err = k.scale(job, 10)
	must.NoError(t, err)
	upsertAdmissionPolicies(t, s, testAdmissionPolicy("few", nil, "deny", `job.TaskGroups.all(g, g.Count <= 5)`))

	raised := withImage(job, "app:2")
	raised.TaskGroups[0].Scaling.Min = 20
	raised.TaskGroups[0].Count = 20
	k.refused(http.StatusForbidden, raised, "few violated")
	raised.TaskGroups[0].Count = 2 // not valid by itself, so the plan and the registration refuse it
	_, err = k.register(raised)
	must.Error(t, err)

	var resp structs.JobDeregisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(rpcClient(t, s), "Job.Deregister", &structs.JobDeregisterRequest{
		JobID: job.ID, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
	}, &resp))
	k.refused(http.StatusForbidden, withImage(job, "app:3"), "few violated", "the job is stopped", "with -reset-counts")
}

// submitQuota gives the default namespace a quota for memory that is enforced at
// submission.
func submitQuota(t *testing.T, s *Server, mb int) {
	t.Helper()
	store := s.fsm.State()
	index, err := store.LatestIndex()
	must.NoError(t, err)
	must.NoError(t, store.UpsertQuotaSpecs(structs.MsgTypeTestSetup, index+1, []*structs.QuotaSpec{{
		Name: "small", Enforce: structs.QuotaEnforceSubmit,
		Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{MemoryMB: mb}}},
	}}))
	ns := mock.Namespace()
	ns.Name, ns.Quota = structs.DefaultNamespace, "small"
	must.NoError(t, store.UpsertNamespaces(index+2, []*structs.Namespace{ns}))
}

// A quota that is enforced at submission decides on the kept counts by the same
// rule.
func TestJobEndpoint_KeptCounts_Quota(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := admissionServer(t)
	defer cleanup()
	k := &keptCountTest{t: t, s: s, preserve: true}
	job := keptCountJob(false)
	_, err := k.register(job)
	must.NoError(t, err)
	_, err = k.scale(job, 40)
	must.NoError(t, err)

	submitQuota(t, s, 30*256)

	k.goes(withImage(job, "app:2"), 40, `exceeds quota "small"`, "the job file says 2", "asks for no more")
	k.refused(http.StatusBadRequest, withMemory(job, 512), `exceeds quota "small"`, "memory 512 MB instead of 256 MB",
		"without -preserve-counts", "change the quota")
	(&keptCountTest{t: t, s: s}).goes(withMemory(job, 512), 2)
}

// withGroup returns a new version of the job file with another group like the
// first one, or with that count and memory for a group that it has.
func withGroup(job *structs.Job, name string, count, mb int) *structs.Job {
	job = job.Copy()
	tg := job.LookupTaskGroup(name)
	if tg == nil {
		tg = job.TaskGroups[0].Copy()
		tg.Name, tg.Scaling = name, nil
		job.TaskGroups = append(job.TaskGroups, tg)
	}
	tg.Count, tg.Tasks[0].Resources.MemoryMB = count, mb
	return job
}

// scaledUp registers the job file and scales its first group.
func (k *keptCountTest) scaledUp(job *structs.Job, count int) {
	k.t.Helper()
	_, err := k.register(job)
	must.NoError(k.t, err)
	_, err = k.scale(job, count)
	must.NoError(k.t, err)
}

// What the update itself breaks is refused: the running version met the rule.
func TestJobEndpoint_KeptCounts_BrokenByUpdate(t *testing.T) {
	ci.Parallel(t)
	const rule = `job.TaskGroups.all(g, g.Count <= 3 || g.Tasks.all(t, t.Config.image.startsWith("trusted/")))`

	t.Run("met before", func(t *testing.T) {
		s, cleanup := admissionServer(t)
		defer cleanup()
		k := &keptCountTest{t: t, s: s, preserve: true}
		job := withImage(keptCountJob(false), "trusted/app:1")
		upsertAdmissionPolicies(t, s, testAdmissionPolicy("trusted", nil, "deny", rule))
		k.scaledUp(job, 10)

		k.goes(withImage(job, "trusted/app:2"), 10)
		msg := k.refused(http.StatusForbidden, withImage(job, "app:3"), "trusted violated", "the job file says 2",
			`the running version meets policy "trusted" and the new version does not`,
			"keep what the policy asks for", "without -preserve-counts", "change the policy")
		must.StrNotContains(t, msg, "ask for no more")
	})

	t.Run("not met before", func(t *testing.T) {
		s, cleanup := admissionServer(t)
		defer cleanup()
		k := &keptCountTest{t: t, s: s, preserve: true}
		job := keptCountJob(false)
		k.scaledUp(job, 10)
		upsertAdmissionPolicies(t, s, testAdmissionPolicy("trusted", nil, "deny", rule))

		k.goes(withImage(job, "app:2"), 10, "trusted violated", "asks for no more than the running version")
	})

	t.Run("not known before", func(t *testing.T) {
		s, cleanup := admissionServer(t)
		defer cleanup()
		k := &keptCountTest{t: t, s: s, preserve: true}
		job := keptCountJob(false)
		k.scaledUp(job, 10)
		upsertAdmissionPolicies(t, s, testAdmissionPolicy("signed", nil, "deny",
			`job.TaskGroups.all(g, g.Count <= 3 || g.Tasks.all(t, t.Config.signed == "yes"))`))

		job = withImage(job, "app:2")
		job.TaskGroups[0].Tasks[0].Config["signed"] = "no"
		k.refused(http.StatusForbidden, job, "signed violated", `policy "signed" could not be evaluated for the running version`)
	})
}

// A limit on the job as a whole looks at all groups, so a warning needs that none
// of them asks for more, also not one whose count comes from the job file.
func TestJobEndpoint_KeptCounts_OtherGroups(t *testing.T) {
	ci.Parallel(t)
	limits := []struct {
		name, limit string
		status      int
		set         func(t *testing.T, s *Server, allocs int)
	}{
		{"policy", `policy "total"`, http.StatusForbidden, func(t *testing.T, s *Server, allocs int) {
			upsertAdmissionPolicies(t, s, testAdmissionPolicy("total", nil, "deny",
				fmt.Sprintf(`job.TaskGroups.map(g, lists.range(g.Count)).flatten().size() <= %d`, allocs)))
		}},
		{"quota", "the quota", http.StatusBadRequest, func(t *testing.T, s *Server, allocs int) { submitQuota(t, s, allocs*256) }},
	}
	for _, tc := range limits {
		t.Run(tc.name, func(t *testing.T) {
			s, cleanup := admissionServer(t)
			defer cleanup()
			k := &keptCountTest{t: t, s: s}
			job := withGroup(keptCountJob(true), "api", 2, 256)
			tc.set(t, s, 12)
			k.scaledUp(job, 10)

			// The running version is within the limit.
			meets := "the running version meets " + tc.limit + " and the new version does not"
			k.goes(withImage(job, "app:2"), 10)
			k.refused(tc.status, withGroup(job, "new", 1, 256), meets, `group "new" is new, with a count of 1`, "keep what the "+tc.name)
			k.refused(tc.status, withGroup(job, "api", 3, 256), meets, `group "api" has a count of 3 instead of 2`)

			// It is over the limit already.
			tc.set(t, s, 11)
			k.goes(withImage(job, "app:3"), 10, "asks for no more than the running version")
			for _, more := range []struct {
				job  *structs.Job
				text string
			}{
				{withGroup(job, "new", 1, 256), `group "new" is new, with a count of 1`},
				{withGroup(job, "api", 3, 256), `group "api" has a count of 3 instead of 2`},
				{withGroup(job, "api", 2, 300), `each allocation of group "api" asks for more than in the running version: memory 300 MB instead of 256 MB`},
			} {
				msg := k.refused(tc.status, more.job, more.text, "ask for no more than the running version", "with -reset-counts")
				must.StrNotContains(t, msg, "the running version meets")
			}

			// Less in another group is no more.
			k.goes(withGroup(withImage(job, "app:4"), "api", 1, 128), 10)
		})
	}
}

// The quota counts tasks that run one after the other only once, so a job can need
// more of it with the same tasks.
func TestJobEndpoint_KeptCounts_QuotaLifecycle(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := admissionServer(t)
	defer cleanup()
	k := &keptCountTest{t: t, s: s, preserve: true}
	job := keptCountJob(false)
	first := job.TaskGroups[0].Tasks[0].Copy()
	first.Name, first.Lifecycle = "first", &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPrestart}
	first.Services = nil
	job.TaskGroups[0].Tasks = append(job.TaskGroups[0].Tasks, first)
	k.scaledUp(job, 10)
	submitQuota(t, s, 9*256)

	k.goes(withImage(job, "app:2"), 10, "asks for no more than the running version")
	beside := withImage(job, "app:3")
	beside.TaskGroups[0].Tasks[1].Lifecycle = nil
	k.refused(http.StatusBadRequest, beside, `exceeds quota "small"`, "the job as a whole asks for more of the quota than the running version")
}

// A revert keeps the count of a scaled group too. Its texts speak of the version
// that the job goes back to, and name only what helps a revert.
func TestJobEndpoint_KeptCounts_Revert(t *testing.T) {
	ci.Parallel(t)
	var closed atomic.Bool
	hook := newTestWebhook(t, func(*admission.ReviewRequest) *admission.ReviewResponse {
		return &admission.ReviewResponse{Allowed: !closed.Load(), Message: "not now"}
	})
	webhook := &config.AdmissionWebhookConfig{Name: "check", URL: hook.URL}

	// start returns a job that runs with a count of 10, and has the older
	// version 0 with 2.
	start := func(t *testing.T, older, running *structs.Job) *keptCountTest {
		s, cleanup := admissionServer(t, webhook)
		t.Cleanup(cleanup)
		k := &keptCountTest{t: t, s: s}
		_, err := k.register(older)
		must.NoError(t, err)
		k.scaledUp(running, 10)
		return k
	}
	revert := func(k *keptCountTest, job *structs.Job) (string, error) {
		var resp structs.JobRegisterResponse
		err := msgpackrpc.CallWithCodec(rpcClient(k.t, k.s), "Job.Revert", &structs.JobRevertRequest{
			JobID: job.ID, JobVersion: 0,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
		}, &resp)
		return resp.Warnings, err
	}
	check := func(t *testing.T, text string, parts ...string) {
		t.Helper()
		for _, part := range append(parts, `group "web" keeps its count of 10`, "for its scaling policy",
			"the version that the job goes back to says 2") {
			must.StrContains(t, text, part)
		}
		for _, other := range []string{"-reset-counts", "-preserve-counts", "job file", "the new version"} {
			must.StrNotContains(t, text, other)
		}
	}
	few := testAdmissionPolicy("few", nil, "deny", `job.TaskGroups.all(g, g.Count <= 5)`)
	older := keptCountJob(true)

	t.Run("policy", func(t *testing.T) {
		k := start(t, older, withMemory(older, 128))
		upsertAdmissionPolicies(t, k.s, few)
		_, err := revert(k, older)
		must.ErrorContains(t, err, "few violated")
		check(t, err.Error(), "memory 256 MB instead of 128 MB",
			`Ways out: lower the count first with "norca job scale", or change the policy`)
		must.Eq(t, 10, k.stored(older).TaskGroups[0].Count)

		// It helps.
		_, err = k.scale(older, 5)
		must.NoError(t, err)
		_, err = revert(k, older)
		must.NoError(t, err)
		must.Eq(t, 5, k.stored(older).TaskGroups[0].Count)
	})
	t.Run("policy met by the running version", func(t *testing.T) {
		k := start(t, older, withImage(older, "trusted/app"))
		upsertAdmissionPolicies(t, k.s, testAdmissionPolicy("trusted", nil, "deny",
			`job.TaskGroups.all(g, g.Count <= 3 || g.Tasks.all(t, t.Config.image.startsWith("trusted/")))`))
		_, err := revert(k, older)
		must.ErrorContains(t, err, "trusted violated")
		check(t, err.Error(), `the running version meets policy "trusted" and the version that the job goes back to does not`,
			`Ways out: lower the count first with "norca job scale", or change the policy`)
	})
	t.Run("quota", func(t *testing.T) {
		k := start(t, older, withMemory(older, 128))
		submitQuota(t, k.s, 5*256)
		_, err := revert(k, older)
		must.StrHasPrefix(t, `RPC Error:: 400,job demand exceeds quota "small"`, err.Error())
		check(t, err.Error(), `Ways out: lower the count first with "norca job scale", or change the quota`)
	})
	t.Run("warning", func(t *testing.T) {
		k := start(t, older, withImage(older, "app:2"))
		upsertAdmissionPolicies(t, k.s, few)
		warnings, err := revert(k, older)
		must.NoError(t, err)
		check(t, warnings, "few violated", "the job goes on with 10 allocations")
		must.Eq(t, "app:1", k.stored(older).TaskGroups[0].Tasks[0].Config["image"].(string))
		must.Eq(t, 10, k.stored(older).TaskGroups[0].Count)
	})
	t.Run("webhook", func(t *testing.T) {
		k := start(t, older, withImage(older, "app:2"))
		closed.Store(true)
		_, err := revert(k, older)
		must.ErrorContains(t, err, "not now")
		check(t, err.Error())
	})
}

// A follower gives the status of the leader: 400 for the quota, as for one that the
// counts of the job file exceed, and 403 for a policy.
func TestJobEndpoint_KeptCounts_Forwarded(t *testing.T) {
	ci.Parallel(t)
	leader, follower := edgeTestCluster(t)
	older := keptCountJob(true)
	k := &keptCountTest{t: t, s: leader}
	_, err := k.register(older)
	must.NoError(t, err)
	k.scaledUp(withMemory(older, 128), 10)

	k = &keptCountTest{t: t, s: follower}
	check := func(status int, text string) {
		t.Helper()
		_, registerErr := k.register(older)
		_, planErr := k.plan(older)
		revertErr := msgpackrpc.CallWithCodec(rpcClient(t, follower), "Job.Revert", &structs.JobRevertRequest{
			JobID: older.ID, JobVersion: 0,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: older.Namespace},
		}, &structs.JobRegisterResponse{})
		for name, err := range map[string]error{"register": registerErr, "plan": planErr, "revert": revertErr} {
			code, msg, _ := structs.CodeFromRPCCodedErr(err)
			must.Eq(t, status, code, must.Sprintf("%s: %v", name, err))
			must.StrContains(t, msg, text)
		}
	}
	upsertAdmissionPolicies(t, leader, testAdmissionPolicy("few", nil, "deny", `job.TaskGroups.all(g, g.Count <= 5)`))
	check(http.StatusForbidden, "few violated")
	submitQuota(t, leader, 5*256)
	check(http.StatusBadRequest, `job demand exceeds quota "small"`)
}

func TestKeepScaledCounts_AsksForMore(t *testing.T) {
	ci.Parallel(t)
	stored := keptCountJob(false)
	stored.TaskGroups[0].Count = 40
	task := func(j *structs.Job) *structs.Task { return j.TaskGroups[0].Tasks[0] }

	for _, tc := range []struct {
		name string
		set  func(*structs.Job)
		want []string
	}{
		{"nothing", func(j *structs.Job) { task(j).Config["image"] = "x" }, nil},
		{"less", func(j *structs.Job) { task(j).Resources.MemoryMB = 128; task(j).Resources.CPU = 10 }, nil},
		{"cpu", func(j *structs.Job) { task(j).Resources.CPU = 501 }, []string{"CPU 501 MHz instead of 500 MHz"}},
		{"cores", func(j *structs.Job) { task(j).Resources.CPU, task(j).Resources.Cores = 0, 2 }, []string{"cores 2 instead of 0"}},
		{"memory_max", func(j *structs.Job) { task(j).Resources.MemoryMaxMB = 1024 }, []string{"memory_max 1024 MB instead of 256 MB"}},
		{"memory_max as the memory", func(j *structs.Job) { task(j).Resources.MemoryMaxMB = 256 }, nil},
		{"disk", func(j *structs.Job) { j.TaskGroups[0].EphemeralDisk.SizeMB = 999 }, []string{"disk 999 MB instead of 150 MB"}},
		{"device", func(j *structs.Job) {
			task(j).Resources.Devices = structs.ResourceDevices{{Name: "nvidia/gpu", Count: 1}}
		}, []string{`devices "nvidia/gpu" 1 instead of 0`}},
		{"port", func(j *structs.Job) {
			j.TaskGroups[0].Networks[0].DynamicPorts = append(j.TaskGroups[0].Networks[0].DynamicPorts, structs.Port{Label: "new"})
		}, []string{"ports 3 instead of 2"}},
		{"new task", func(j *structs.Job) {
			extra := task(j).Copy()
			extra.Name, extra.Resources = "extra", &structs.Resources{CPU: 1, MemoryMB: 10}
			extra.Lifecycle = &structs.TaskLifecycleConfig{Hook: structs.TaskLifecycleHookPrestart}
			j.TaskGroups[0].Tasks = append(j.TaskGroups[0].Tasks, extra)
		}, []string{"CPU 501 MHz instead of 500 MHz", "memory 266 MB instead of 256 MB", "memory_max 266 MB instead of 256 MB"}},
		{"moved between tasks", func(j *structs.Job) {
			extra := task(j).Copy()
			extra.Name, extra.Resources = "extra", &structs.Resources{CPU: 100, MemoryMB: 56}
			task(j).Resources.CPU, task(j).Resources.MemoryMB = 400, 200
			j.TaskGroups[0].Tasks = append(j.TaskGroups[0].Tasks, extra)
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated := stored.Copy()
			updated.TaskGroups[0].Count = 2
			tc.set(updated)
			kept := keepScaledCounts(stored, updated, true, false)
			must.Len(t, 1, kept.groups)
			must.Eq(t, tc.want, kept.groups[0].more)
			must.SliceEmpty(t, kept.more)
		})
	}
}
