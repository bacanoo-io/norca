// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

// submissionOf is the source that the tests below send with a version of a job.
func submissionOf(release string) *structs.JobSubmission {
	return &structs.JobSubmission{
		Source:        fmt.Sprintf("job \"web\" { meta { release = %q } }", release),
		Format:        "hcl2",
		VariableFlags: map[string]string{"release": release},
		Variables:     fmt.Sprintf("release = %q", release),
	}
}

// registerRelease registers the job with the release in its meta and in its
// source, and returns the job as the server has it.
func registerRelease(t *testing.T, s *Server, job *structs.Job, release, token string) *structs.Job {
	t.Helper()
	job = job.Copy()
	job.Meta = map[string]string{"release": release}
	var resp structs.JobRegisterResponse
	must.NoError(t, s.RPC("Job.Register", &structs.JobRegisterRequest{
		Job:          job,
		Submission:   submissionOf(release),
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace, AuthToken: token},
	}, &resp))
	stored, err := s.State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.NotNil(t, stored)
	must.Eq(t, release, stored.Meta["release"])
	return stored
}

func getSubmission(s *Server, job *structs.Job, version uint64, token string) (*structs.JobSubmission, error) {
	var resp structs.JobSubmissionResponse
	err := s.RPC("Job.GetJobSubmission", &structs.JobSubmissionRequest{
		JobID:        job.ID,
		Version:      version,
		QueryOptions: structs.QueryOptions{Region: "global", Namespace: job.Namespace, AuthToken: token},
	}, &resp)
	return resp.Submission, err
}

// mustHaveSource checks that a version of the job has the source of a release,
// filed under that version.
func mustHaveSource(t *testing.T, s *Server, job *structs.Job, version uint64, release, token string) {
	t.Helper()
	stored, err := s.State().JobByIDAndVersion(nil, job.Namespace, job.ID, version)
	must.NoError(t, err)
	must.NotNil(t, stored, must.Sprintf("no version %d", version))
	must.Eq(t, release, stored.Meta["release"])

	want := submissionOf(release)
	want.Namespace, want.JobID, want.Version = job.Namespace, job.ID, version
	want.JobModifyIndex = stored.JobModifyIndex
	got, err := getSubmission(s, job, version, token)
	must.NoError(t, err)
	must.Eq(t, want, got)
}

// TestJobEndpoint_Revert_Submission reverts a job. The version that the revert
// makes must come with the source and the variables of the version it brings
// back: an operator edits and submits what is shown there.
func TestJobEndpoint_Revert_Submission(t *testing.T) {
	ci.Parallel(t)

	s1, root, cleanupS1 := TestACLServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)

	job := mock.MinJob()
	for _, release := range []string{"first", "second", "third"} {
		registerRelease(t, s1, job, release, root.SecretID)
	}

	must.NoError(t, s1.RPC("Job.Revert", &structs.JobRevertRequest{
		JobID:        job.ID,
		JobVersion:   1,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace, AuthToken: root.SecretID},
	}, &structs.JobRegisterResponse{}))

	for version, release := range []string{"first", "second", "third", "second"} {
		mustHaveSource(t, s1, job, uint64(version), release, root.SecretID)
	}

	// The variables of a source may be secrets: reading them takes the right
	// to read the jobs of the namespace.
	for i, tc := range []struct {
		name    string
		policy  string
		allowed bool
	}{
		{name: "other-namespace", policy: mock.NamespacePolicy("other", acl.PolicyWrite, nil)},
		{name: "list-only", policy: mock.NamespacePolicy(job.Namespace, "", []string{acl.NamespaceCapabilityListJobs})},
		{name: "read-job", policy: mock.NamespacePolicy(job.Namespace, "", []string{acl.NamespaceCapabilityReadJob}), allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := mock.CreatePolicyAndToken(t, s1.State(), uint64(1000+10*i), tc.name, tc.policy)
			if tc.allowed {
				mustHaveSource(t, s1, job, 3, "second", token.SecretID)
				return
			}
			got, err := getSubmission(s1, job, 3, token.SecretID)
			must.EqError(t, err, structs.ErrPermissionDenied.Error())
			must.Nil(t, got)
		})
	}
}

// TestDeploymentEndpoint_AutoRevert_Submission is the same for the revert that
// the server does by itself when a deployment fails.
func TestDeploymentEndpoint_AutoRevert_Submission(t *testing.T) {
	ci.Parallel(t)

	s1, cleanupS1 := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanupS1()
	testutil.WaitForLeader(t, s1.RPC)
	write := structs.WriteRequest{Region: "global"}

	cases := []struct {
		name string
		fail func(d *structs.Deployment, alloc *structs.Allocation) (*structs.DeploymentUpdateResponse, error)
	}{
		{
			name: "unhealthy allocation",
			fail: func(d *structs.Deployment, alloc *structs.Allocation) (*structs.DeploymentUpdateResponse, error) {
				var resp structs.DeploymentUpdateResponse
				return &resp, s1.RPC("Deployment.SetAllocHealth", &structs.DeploymentAllocHealthRequest{
					DeploymentID: d.ID, UnhealthyAllocationIDs: []string{alloc.ID}, WriteRequest: write,
				}, &resp)
			},
		},
		{
			name: "failed by the operator",
			fail: func(d *structs.Deployment, _ *structs.Allocation) (*structs.DeploymentUpdateResponse, error) {
				var resp structs.DeploymentUpdateResponse
				return &resp, s1.RPC("Deployment.Fail", &structs.DeploymentFailRequest{
					DeploymentID: d.ID, WriteRequest: write,
				}, &resp)
			},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := mock.MinJob()
			job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
			job.TaskGroups[0].Update.AutoRevert = true

			registerRelease(t, s1, job, "first", "")
			must.NoError(t, s1.RPC("Job.Stable", &structs.JobStabilityRequest{
				JobID: job.ID, JobVersion: 0, Stable: true,
				WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace},
			}, &structs.JobStabilityResponse{}))
			second := registerRelease(t, s1, job, "second", "")
			must.Eq(t, 1, second.Version)

			group := second.TaskGroups[0].Name
			d := structs.NewDeployment(second, 50)
			d.TaskGroups[group] = &structs.DeploymentState{AutoRevert: true, DesiredTotal: 1, PlacedAllocs: 1}
			alloc := mock.Alloc()
			alloc.Job, alloc.JobID, alloc.TaskGroup, alloc.DeploymentID = second, second.ID, group, d.ID
			index := uint64(1000 + 10*i)
			must.NoError(t, s1.State().UpsertDeployment(index, d))
			must.NoError(t, s1.State().UpsertAllocs(structs.MsgTypeTestSetup, index+1, []*structs.Allocation{alloc}))

			resp, err := tc.fail(d, alloc)
			must.NoError(t, err)
			must.NotNil(t, resp.RevertedJobVersion)
			must.Eq(t, 0, *resp.RevertedJobVersion)

			mustHaveSource(t, s1, job, 1, "second", "")
			mustHaveSource(t, s1, job, 2, "first", "")
		})
	}
}
