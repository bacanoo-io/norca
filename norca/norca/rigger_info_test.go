// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/boundedproc"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	norcaversion "github.com/bacanoo-io/norca/norca/version"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/fetch"
)

// The servers tell a client how they run the operations of Rigger: in a
// process of their own, with the limits of their configuration, the defaults
// where none is set, and whether the memory is bounded on their system.
func TestRigger_Info(t *testing.T) {
	ci.Parallel(t)

	tests := []struct {
		name     string
		config   func(*Config)
		expected RiggerInfo
	}{
		{
			name:   "the defaults",
			config: func(*Config) {},
			expected: RiggerInfo{
				Version: norcaversion.NorcaVersion,
				Evaluation: RiggerEvaluationInfo{
					Mode: RiggerEvaluationProcess, MaxMemory: 1 << 30, MemoryEnforced: boundedproc.MemoryLimited,
					MaxTime: time.Minute, EngineMaxTime: 30 * time.Second, MaxSteps: rigger.DefaultLimits().Steps,
				},
				Fetch: RiggerFetchInfo{
					TreeMaxBytes: 1 << 30, FileMaxBytes: 128 << 20, TreeMaxFiles: 100_000, MirrorMaxBytes: 1 << 30,
				},
			},
		},
		{
			name: "set in the configuration",
			config: func(c *Config) {
				c.RiggerProcessLimits = RiggerProcessLimits{Memory: 256 << 20, Time: 90 * time.Second}
				c.RiggerEvaluationSteps = 5000
				c.RiggerFetchLimits = fetch.Limits{TreeBytes: 2 << 20, FileBytes: 1 << 20, TreeFiles: 50, MirrorBytes: 4 << 20}
			},
			expected: RiggerInfo{
				Version: norcaversion.NorcaVersion,
				Evaluation: RiggerEvaluationInfo{
					Mode: RiggerEvaluationProcess, MaxMemory: 256 << 20, MemoryEnforced: boundedproc.MemoryLimited,
					MaxTime: 90 * time.Second, EngineMaxTime: 30 * time.Second, MaxSteps: 5000,
				},
				Fetch: RiggerFetchInfo{TreeMaxBytes: 2 << 20, FileMaxBytes: 1 << 20, TreeMaxFiles: 50, MirrorMaxBytes: 4 << 20},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ci.Parallel(t)

			s, cleanup := TestServer(t, tt.config)
			t.Cleanup(cleanup)
			testutil.WaitForLeader(t, s.RPC)

			req := RiggerInfoRequest{QueryOptions: structs.QueryOptions{Region: s.config.Region}}

			var resp RiggerInfoResponse

			must.NoError(t, s.RPC("Rigger.Info", &req, &resp))
			must.Eq(t, tt.expected, resp.Info)
			must.Positive(t, resp.Index)
		})
	}
}

// The limits of the servers are read with the right to plan a stack in the
// namespace of the request (read on its releases), as the operations they
// bound: a token without it, or without any right, reads nothing.
func TestRigger_InfoACL(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanup := TestACLServer(t, nil)
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)

	releases := mock.CreatePolicyAndToken(t, s.State(), 1001, "info-releases",
		`namespace "default" { object "rigger.norca.io/Release" { capabilities = ["read"] } }`)
	elsewhere := mock.CreatePolicyAndToken(t, s.State(), 1003, "info-elsewhere",
		`namespace "other" { object "rigger.norca.io/Release" { capabilities = ["read"] } }`)
	jobs := mock.CreatePolicyAndToken(t, s.State(), 1005, "info-jobs",
		`namespace "default" { policy = "read" }`)

	tests := []struct {
		name  string
		token string
		err   error
	}{
		{name: "anonymous", err: structs.ErrPermissionDenied},
		{name: "read on releases", token: releases.SecretID},
		{name: "read on releases of another namespace", token: elsewhere.SecretID, err: structs.ErrPermissionDenied},
		{name: "read on the jobs of the namespace", token: jobs.SecretID, err: structs.ErrPermissionDenied},
		{name: "management", token: root.SecretID},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := RiggerInfoRequest{QueryOptions: structs.QueryOptions{
				Region: s.config.Region, Namespace: structs.DefaultNamespace, AuthToken: tt.token,
			}}

			var resp RiggerInfoResponse

			err := s.RPC("Rigger.Info", &req, &resp)
			if tt.err != nil {
				must.ErrorContains(t, err, tt.err.Error())

				return
			}

			must.NoError(t, err)
			must.Eq(t, RiggerEvaluationProcess, resp.Info.Evaluation.Mode)
		})
	}
}
