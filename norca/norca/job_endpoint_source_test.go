// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

// sourcedJob registers versions of one job and looks at their sources.
type sourcedJob struct {
	t   *testing.T
	srv *Server
	job *structs.Job
}

func startSourcedJob(t *testing.T) *sourcedJob {
	t.Helper()
	srv, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, srv.RPC)
	job := mock.MinJob()
	job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	job.TaskGroups[0].Update.AutoRevert = true
	return &sourcedJob{t: t, srv: srv, job: job}
}

func (s *sourcedJob) write() structs.WriteRequest {
	return structs.WriteRequest{Region: "global", Namespace: s.job.Namespace}
}

// register registers the next version of the job as a client does that has read
// the last one. No source is sent when it is empty.
func (s *sourcedJob) register(release, source string) *structs.Job {
	s.t.Helper()
	job := s.stored()
	if job == nil {
		job = s.job
	}
	job = job.Copy()
	job.Meta = map[string]string{"release": release}
	req := &structs.JobRegisterRequest{Job: job, WriteRequest: s.write()}
	if source != "" {
		req.Submission = &structs.JobSubmission{Source: source, Format: "hcl2"}
	}
	must.NoError(s.t, s.srv.RPC("Job.Register", req, &structs.JobRegisterResponse{}))
	return s.stored()
}

func (s *sourcedJob) stored() *structs.Job {
	s.t.Helper()
	job, err := s.srv.State().JobByID(nil, s.job.Namespace, s.job.ID)
	must.NoError(s.t, err)
	return job
}

// sources checks the sources of the versions from 0 on, up to the last one. An
// empty text is a version without a source.
func (s *sourcedJob) sources(want ...string) {
	s.t.Helper()
	must.Eq(s.t, uint64(len(want)-1), s.stored().Version)
	got := make([]string, len(want))
	for version := range want {
		var resp structs.JobSubmissionResponse
		must.NoError(s.t, s.srv.RPC("Job.GetJobSubmission", &structs.JobSubmissionRequest{
			JobID:        s.job.ID,
			Version:      uint64(version),
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: s.job.Namespace},
		}, &resp))
		if resp.Submission != nil {
			got[version] = resp.Submission.Source
			must.Eq(s.t, uint64(version), resp.Submission.Version)
		}
	}
	must.Eq(s.t, want, got)
}

// A changed job that is registered without its source has none: that of another
// version would show an operator what does not run.
func TestJobEndpoint_Register_NoSource(t *testing.T) {
	ci.Parallel(t)
	s := startSourcedJob(t)
	s.register("first", "source of the first")
	s.register("second", "")
	s.sources("source of the first", "")
	s.register("third", "source of the third")
	s.register("fourth", "")
	s.sources("source of the first", "", "source of the third", "")
}

// A revert brings a version back with its source, or without one when it had
// none.
func TestJobEndpoint_Revert_Source(t *testing.T) {
	ci.Parallel(t)
	s := startSourcedJob(t)
	s.register("first", "source of the first")
	s.register("second", "")
	s.register("third", "source of the third")
	for _, version := range []uint64{0, 1} {
		must.NoError(t, s.srv.RPC("Job.Revert", &structs.JobRevertRequest{
			JobID: s.job.ID, JobVersion: version, WriteRequest: s.write(),
		}, &structs.JobRegisterResponse{}))
	}
	s.sources("source of the first", "", "source of the third", "source of the first", "")
	must.Eq(t, "second", s.stored().Meta["release"])
}

// The version that a failed deployment brings back has its source as well.
func TestDeploymentEndpoint_Rollback_Source(t *testing.T) {
	ci.Parallel(t)

	for name, fail := range map[string]func(s *sourcedJob, d *structs.Deployment, alloc *structs.Allocation) error{
		"unhealthy allocation": func(s *sourcedJob, d *structs.Deployment, alloc *structs.Allocation) error {
			return s.srv.RPC("Deployment.SetAllocHealth", &structs.DeploymentAllocHealthRequest{
				DeploymentID: d.ID, UnhealthyAllocationIDs: []string{alloc.ID}, WriteRequest: s.write(),
			}, &structs.DeploymentUpdateResponse{})
		},
		"failed by hand": func(s *sourcedJob, d *structs.Deployment, _ *structs.Allocation) error {
			return s.srv.RPC("Deployment.Fail", &structs.DeploymentFailRequest{
				DeploymentID: d.ID, WriteRequest: s.write(),
			}, &structs.DeploymentUpdateResponse{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := startSourcedJob(t)
			s.register("first", "source of the first")
			must.NoError(t, s.srv.RPC("Job.Stable", &structs.JobStabilityRequest{
				JobID: s.job.ID, JobVersion: 0, Stable: true, WriteRequest: s.write(),
			}, &structs.JobStabilityResponse{}))
			second := s.register("second", "source of the second")

			group := second.TaskGroups[0].Name
			d := structs.NewDeployment(second, 50)
			d.TaskGroups[group] = &structs.DeploymentState{AutoRevert: true, DesiredTotal: 1, PlacedAllocs: 1}
			alloc := mock.Alloc()
			alloc.Job, alloc.JobID, alloc.TaskGroup, alloc.DeploymentID = second, second.ID, group, d.ID
			must.NoError(t, s.srv.State().UpsertDeployment(1000, d))
			must.NoError(t, s.srv.State().UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{alloc}))

			must.NoError(t, fail(s, d, alloc))
			must.Eq(t, "first", s.stored().Meta["release"])
			s.sources("source of the first", "source of the second", "source of the first")
		})
	}
}

// A stopped job is the same job, and is started again from its source. A scaled
// one keeps its version, and with it the source.
func TestJobEndpoint_StopAndScale_Source(t *testing.T) {
	ci.Parallel(t)
	s := startSourcedJob(t)
	s.register("first", "source of the first")

	must.NoError(t, s.srv.RPC("Job.Scale", &structs.JobScaleRequest{
		JobID:        s.job.ID,
		Target:       map[string]string{structs.ScalingTargetGroup: s.job.TaskGroups[0].Name},
		Count:        pointer.Of(int64(2)),
		WriteRequest: s.write(),
	}, &structs.JobRegisterResponse{}))
	must.Eq(t, 2, s.stored().TaskGroups[0].Count)
	s.sources("source of the first")

	must.NoError(t, s.srv.RPC("Job.Deregister", &structs.JobDeregisterRequest{
		JobID: s.job.ID, WriteRequest: s.write(),
	}, &structs.JobDeregisterResponse{}))
	must.True(t, s.stored().Stop)
	s.sources("source of the first", "source of the first")
}
