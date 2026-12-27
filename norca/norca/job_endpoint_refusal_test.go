// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/hashicorp/consul/api"
	"github.com/hashicorp/go-multierror"
	vapi "github.com/hashicorp/vault/api"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/command/agent/consul"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/admission"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
)

// ambiguousNativeJob returns a job that a mutator refuses.
func ambiguousNativeJob() *structs.Job {
	job := mock.Job()
	tg := job.TaskGroups[0]
	tg.Networks = structs.Networks{{Mode: "bridge"}}
	other := tg.Tasks[0].Copy()
	other.Name = "other"
	tg.Tasks = append(tg.Tasks, other)
	tg.Services = []*structs.Service{{Name: "native", Provider: structs.ServiceProviderConsul,
		PortLabel: "9999", Connect: &structs.ConsulConnect{Native: true}}}
	return job
}

// TestJobEndpoint_RefusalStatus: a request that is refused for what it says has
// a status of the client, whichever server receives it.
func TestJobEndpoint_RefusalStatus(t *testing.T) {
	ci.Parallel(t)

	leader, follower := edgeTestCluster(t)

	write := structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace}
	register := func(s *Server, job *structs.Job, change func(*structs.JobRegisterRequest)) error {
		req := &structs.JobRegisterRequest{Job: job, WriteRequest: write}
		if change != nil {
			change(req)
		}
		return s.RPC("Job.Register", req, &structs.JobRegisterResponse{})
	}
	plan := func(s *Server, job *structs.Job) error {
		return s.RPC("Job.Plan", &structs.JobPlanRequest{Job: job, WriteRequest: write}, &structs.JobPlanResponse{})
	}
	validate := func(s *Server, job *structs.Job) error {
		return s.RPC("Job.Validate", &structs.JobValidateRequest{Job: job, WriteRequest: write}, &structs.JobValidateResponse{})
	}
	revert := func(s *Server, id string, version uint64, prior *uint64) error {
		return s.RPC("Job.Revert", &structs.JobRevertRequest{JobID: id, JobVersion: version, EnforcePriorVersion: prior,
			WriteRequest: write}, &structs.JobRegisterResponse{})
	}
	dispatch := func(s *Server, id string, meta map[string]string, payload []byte) error {
		return s.RPC("Job.Dispatch", &structs.JobDispatchRequest{JobID: id, Meta: meta, Payload: payload,
			WriteRequest: write}, &structs.JobDispatchResponse{})
	}
	force := func(s *Server, id string) error {
		return s.RPC("Periodic.Force", &structs.PeriodicForceRequest{JobID: id, WriteRequest: write},
			&structs.PeriodicForceResponse{})
	}
	evaluate := func(s *Server, id string) error {
		return s.RPC("Job.Evaluate", &structs.JobEvaluateRequest{JobID: id, WriteRequest: write},
			&structs.JobRegisterResponse{})
	}
	stable := func(s *Server, id string, version uint64) error {
		return s.RPC("Job.Stable", &structs.JobStabilityRequest{JobID: id, JobVersion: version, Stable: true,
			WriteRequest: write}, &structs.JobStabilityResponse{})
	}
	stop := func(id string) {
		must.NoError(t, leader.RPC("Job.Deregister", &structs.JobDeregisterRequest{JobID: id, WriteRequest: write},
			&structs.JobDeregisterResponse{}))
	}

	web := mock.Job()
	must.NoError(t, register(leader, web.Copy(), nil))
	second := web.Copy()
	second.Priority++
	must.NoError(t, register(leader, second, nil))

	parameterized := mock.BatchJob()
	parameterized.ParameterizedJob = &structs.ParameterizedJobConfig{Payload: structs.DispatchPayloadForbidden}
	must.NoError(t, register(leader, parameterized.Copy(), nil))
	stopped := parameterized.Copy()
	stopped.ID = "stopped"
	must.NoError(t, register(leader, stopped.Copy(), nil))
	stop(stopped.ID)

	periodic := mock.PeriodicJob()
	must.NoError(t, register(leader, periodic.Copy(), nil))
	stoppedPeriodic := mock.PeriodicJob()
	must.NoError(t, register(leader, stoppedPeriodic.Copy(), nil))
	stop(stoppedPeriodic.ID)

	invalid := mock.Job()
	invalid.TaskGroups = nil
	unknownPool := mock.Job()
	unknownPool.NodePool = "nowhere"
	otherNamespace := mock.Job()
	otherNamespace.Namespace = "other"
	otherType := mock.BatchJob()
	otherType.ID = web.ID

	cases := []struct {
		name string
		call func(s *Server) error
		code int
		text string
	}{
		{"register, no job", func(s *Server) error { return register(s, nil, nil) }, 400, "missing job"},
		{"register, other namespace", func(s *Server) error { return register(s, otherNamespace.Copy(), nil) }, 400, "mismatched request namespace"},
		{"register, invalid job", func(s *Server) error { return register(s, invalid.Copy(), nil) }, 400, "Missing job task groups"},
		{"register, unknown pool", func(s *Server) error { return register(s, unknownPool.Copy(), nil) }, 400, "nonexistent node pool"},
		{"register, mutator", func(s *Server) error { return register(s, ambiguousNativeJob(), nil) }, 400, "error in job mutator connect: "},
		{"register, other type", func(s *Server) error { return register(s, otherType.Copy(), nil) }, 400, "cannot update job from type"},
		{"register, enforced index", func(s *Server) error {
			return register(s, web.Copy(), func(r *structs.JobRegisterRequest) { r.EnforceIndex = true })
		}, 409, RegisterEnforceIndexErrPrefix},

		{"plan, no job", func(s *Server) error { return plan(s, nil) }, 400, "Job required"},
		{"plan, other namespace", func(s *Server) error { return plan(s, otherNamespace.Copy()) }, 400, "mismatched request namespace"},
		{"plan, invalid job", func(s *Server) error { return plan(s, invalid.Copy()) }, 400, "Missing job task groups"},
		{"plan, unknown pool", func(s *Server) error { return plan(s, unknownPool.Copy()) }, 400, "nonexistent node pool"},
		{"plan, mutator", func(s *Server) error { return plan(s, ambiguousNativeJob()) }, 400, "error in job mutator connect: "},

		{"validate, no job", func(s *Server) error { return validate(s, nil) }, 400, "missing job"},
		{"validate, other namespace", func(s *Server) error { return validate(s, otherNamespace.Copy()) }, 400, "mismatched request namespace"},
		{"validate, mutator", func(s *Server) error { return validate(s, ambiguousNativeJob()) }, 400, "error in job mutator connect: "},

		{"revert, no ID", func(s *Server) error { return revert(s, "", 0, nil) }, 400, "missing job ID"},
		{"revert, unknown job", func(s *Server) error { return revert(s, "unknown", 0, nil) }, 404, "not found"},
		{"revert, current version", func(s *Server) error { return revert(s, web.ID, 1, nil) }, 400, "current version"},
		{"revert, unknown version", func(s *Server) error { return revert(s, web.ID, 9, nil) }, 404, "version 9 not found"},
		{"revert, enforced version", func(s *Server) error { return revert(s, web.ID, 0, pointer.Of(uint64(7))) }, 409, "enforcing version 7"},

		{"dispatch, no ID", func(s *Server) error { return dispatch(s, "", nil, nil) }, 400, "missing parameterized job ID"},
		{"dispatch, unknown job", func(s *Server) error { return dispatch(s, "unknown", nil, nil) }, 404, "not found"},
		{"dispatch, other job", func(s *Server) error { return dispatch(s, web.ID, nil, nil) }, 400, "not a parameterized job"},
		{"dispatch, stopped job", func(s *Server) error { return dispatch(s, stopped.ID, nil, nil) }, 400, "is stopped"},
		{"dispatch, payload", func(s *Server) error { return dispatch(s, parameterized.ID, nil, []byte("x")) }, 400, "Payload provided but forbidden"},
		{"dispatch, meta", func(s *Server) error { return dispatch(s, parameterized.ID, map[string]string{"a": "b"}, nil) }, 400, "unpermitted metadata"},

		{"scale, other job", func(s *Server) error {
			return s.RPC("Job.Scale", &structs.JobScaleRequest{JobID: web.ID,
				Target:       map[string]string{structs.ScalingTargetJob: "other", structs.ScalingTargetGroup: "web"},
				WriteRequest: write}, &structs.JobRegisterResponse{})
		}, 400, "did not match URL"},

		{"force, no ID", func(s *Server) error { return force(s, "") }, 400, "missing job ID"},
		{"force, unknown job", func(s *Server) error { return force(s, "unknown") }, 404, "not found"},
		{"force, other job", func(s *Server) error { return force(s, web.ID) }, 400, "non-periodic"},
		{"force, stopped job", func(s *Server) error { return force(s, stoppedPeriodic.ID) }, 400, "is stopped"},

		{"evaluate, no ID", func(s *Server) error { return evaluate(s, "") }, 400, "missing job ID"},
		{"evaluate, unknown job", func(s *Server) error { return evaluate(s, "unknown") }, 404, "not found"},
		{"evaluate, periodic job", func(s *Server) error { return evaluate(s, periodic.ID) }, 400, "periodic"},

		{"stable, no ID", func(s *Server) error { return stable(s, "", 0) }, 400, "missing job ID"},
		{"stable, unknown version", func(s *Server) error { return stable(s, web.ID, 9) }, 404, "version 9 not found"},
	}
	for where, s := range map[string]*Server{"leader": leader, "follower": follower} {
		for _, tc := range cases {
			t.Run(where+", "+tc.name, func(t *testing.T) {
				err := tc.call(s)
				code, msg, ok := structs.CodeFromRPCCodedErr(err)
				must.True(t, ok, must.Sprintf("no status: %v", err))
				must.Eq(t, tc.code, code)
				must.StrContains(t, msg, tc.text)
				must.StrNotContains(t, msg, "RPC Error")
			})
		}
	}
}

// TestRefused: what gets the status 400.
func TestRefused(t *testing.T) {
	ci.Parallel(t)

	state := asServerError(errors.New("state"))
	denied := structs.NewErrRPCCoded(http.StatusForbidden, "denied")
	for name, tc := range map[string]struct{ err, want error }{
		"none":                   {nil, nil},
		"of the job":             {errors.New("bad"), structs.NewErrRPCCoded(http.StatusBadRequest, "bad")},
		"with a status":          {denied, denied},
		"of the server":          {state, state},
		"of the server, wrapped": {fmt.Errorf("lookup: %w", state), errors.New("lookup: state")},
		"of the server, one of many": {multierror.Append(nil, errors.New("bad"), state),
			multierror.Append(nil, errors.New("bad"), state)},
	} {
		t.Run(name, func(t *testing.T) {
			got := refused(tc.err)
			if tc.want == nil {
				must.NoError(t, got)
				return
			}
			must.EqError(t, got, tc.want.Error())
		})
	}
	must.NoError(t, asServerError(nil))
	must.NoError(t, withoutStatus(nil))
	must.EqError(t, withoutStatus(denied), "denied")
	must.EqError(t, withoutStatus(state), "state")
}

// failingHook is a mutator and a validator whose lookup fails.
type failingHook struct{ err error }

func (failingHook) Name() string { return "failing" }
func (h failingHook) Mutate(*structs.Job) (*structs.Job, []error, error) {
	return nil, nil, h.err
}
func (h failingHook) Validate(*structs.Job) ([]error, error) { return nil, h.err }

// TestJobEndpoint_ServerErrorInHook: an error of the server in the checks of a
// job has no status of the client, also beside errors of the job.
func TestJobEndpoint_ServerErrorInHook(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := admissionServer(t)
	defer cleanup()
	invalid := mock.Job()
	invalid.TaskGroups = nil
	hook := failingHook{asServerError(errors.New("lookup failed"))}

	for _, job := range []*structs.Job{mock.Job(), invalid} {
		req := &structs.JobRegisterRequest{Job: job,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}

		endpoint := NewJobEndpoints(s, nil)
		endpoint.validators = append(endpoint.validators, hook)
		_, _, err := endpoint.admissionControllers(job.Copy(), nil)
		must.ErrorContains(t, err, "lookup failed")
		must.False(t, structs.IsErrRPCCoded(err))

		endpoint = NewJobEndpoints(s, nil)
		endpoint.mutators = append(endpoint.mutators, hook)
		err = endpoint.Register(req, &structs.JobRegisterResponse{})
		must.EqError(t, err, "error in job mutator failing: lookup failed")
	}
}

// TestJobEndpoint_RefusalStatus_Webhooks: a mutating webhook that denies a job
// answers 403 as a validating one does, and one that can't be reached is not a
// fault of the job.
func TestJobEndpoint_RefusalStatus_Webhooks(t *testing.T) {
	ci.Parallel(t)

	denying := newTestWebhook(t, func(*admission.ReviewRequest) *admission.ReviewResponse {
		return &admission.ReviewResponse{Message: "not today"}
	})
	for _, mode := range []string{config.AdmissionWebhookModeMutate, config.AdmissionWebhookModeValidate} {
		t.Run(mode, func(t *testing.T) {
			s, cleanup := admissionServer(t, &config.AdmissionWebhookConfig{
				Name: "gate", URL: denying.URL, Mode: mode, Timeout: 5 * time.Second,
			})
			defer cleanup()
			_, err := admissionRegisterJob(t, s, mock.Job(), "")
			code, msg, _ := structs.CodeFromRPCCodedErr(err)
			must.Eq(t, http.StatusForbidden, code, must.Sprint(err))
			must.StrContains(t, msg, "not today")
			must.StrNotContains(t, msg, "RPC Error")
		})
		t.Run(mode+", dead", func(t *testing.T) {
			s, cleanup := admissionServer(t, &config.AdmissionWebhookConfig{
				Name: "dead", URL: "http://127.0.0.1:1", Mode: mode, Timeout: time.Second,
			})
			defer cleanup()
			_, err := admissionRegisterJob(t, s, mock.Job(), "")
			must.ErrorContains(t, err, `admission webhook "dead" failed`)
			must.False(t, structs.IsErrRPCCoded(err))
			_, err = admissionPlanJob(t, s, mock.Job())
			must.ErrorContains(t, err, `admission webhook "dead" failed`)
			must.False(t, structs.IsErrRPCCoded(err))
		})
	}
}

// TestJobEndpoint_CapacityCheck_ErrorText: the text of the dry run has no code.
func TestJobEndpoint_CapacityCheck_ErrorText(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := admissionServer(t)
	defer cleanup()
	unknownPool := mock.Job()
	unknownPool.NodePool = "nowhere"
	for _, req := range []*structs.JobRegisterRequest{{Job: unknownPool}, {Job: mock.Job(), Rerun: true}} {
		req.WriteRequest = structs.WriteRequest{Region: "global", Namespace: req.Job.Namespace}
		check := NewJobEndpoints(s, nil).capacityCheck(req)
		must.NotEq(t, "", check.Error)
		must.StrNotContains(t, check.Error, "RPC Error")
	}
}

// failingTokenRead is a Consul whose answer for a token is an error.
type failingTokenRead struct {
	consul.ACLsAPI
	err error
}

func (f failingTokenRead) TokenReadSelf(*api.QueryOptions) (*api.ACLToken, *api.QueryMeta, error) {
	return nil, nil, f.err
}

// TestJobEndpoint_RefusalStatus_Tokens: a token that Vault or Consul refuses is a
// fault of the job, a lookup that fails is not.
func TestJobEndpoint_RefusalStatus_Tokens(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := admissionServer(t)
	defer cleanup()
	// Not in the config of the server: it would set up a client.
	s.config.VaultConfig.Enabled = pointer.Of(true)
	s.config.VaultConfig.AllowUnauthenticated = pointer.Of(false)
	const token = "47d33e22-720a-7fe6-7d7f-418bf844a0be"

	vault := func(answer error) error {
		client := &TestVaultClient{}
		client.SetLookupTokenError(token, answer)
		s.vault = client
		job := mock.Job()
		job.VaultToken = token
		job.TaskGroups[0].Tasks[0].Vault = &structs.Vault{Policies: []string{"a"}}
		_, err := jobVaultHook{srv: s}.Validate(job)
		return refused(err)
	}
	must.True(t, structs.IsErrRPCCoded(vault(&vapi.ResponseError{StatusCode: http.StatusForbidden})))
	must.False(t, structs.IsErrRPCCoded(vault(&vapi.ResponseError{StatusCode: http.StatusBadGateway})))
	must.False(t, structs.IsErrRPCCoded(vault(errors.New("no connection"))))

	inConsul := func(answer error, secret string) error {
		checks := NewConsulACLsAPI(failingTokenRead{err: answer}, testlog.HCLogger(t), nil)
		return refused(checks.CheckPermissions(context.Background(), "", &structs.ConsulUsage{KV: true}, secret))
	}
	must.True(t, structs.IsErrRPCCoded(inConsul(nil, "")))
	must.True(t, structs.IsErrRPCCoded(inConsul(api.StatusError{Code: http.StatusForbidden}, token)))
	must.False(t, structs.IsErrRPCCoded(inConsul(api.StatusError{Code: http.StatusBadGateway}, token)))
	must.False(t, structs.IsErrRPCCoded(inConsul(errors.New("no connection"), token)))
}
