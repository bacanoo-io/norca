// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/helper/boundedproc"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	norcaversion "github.com/bacanoo-io/norca/norca/version"
)

// RiggerEvaluationProcess is the mode of the evaluations of the operations
// of a server that runs them in a process of their own
// (design/rig-integration.md 4.6d): a stack overflow or an allocation past
// the memory ends that process and fails the operation, not the server. It
// is the only mode; the field that holds it lets a client tell another one
// that may come.
const RiggerEvaluationProcess = "process"

// RiggerInfoRequest asks for the facts of Rigger on the servers.
type RiggerInfoRequest struct {
	structs.QueryOptions
}

// RiggerInfoResponse holds the facts of Rigger on the servers.
type RiggerInfoResponse struct {
	Info RiggerInfo
	structs.QueryMeta
}

// RiggerInfo is what a client of the operations of Rigger needs to know of
// the servers: how they evaluate modules and stacks, within which limits,
// and their version. The leader answers: it runs the operations.
type RiggerInfo struct {
	// Version is the version of Norca of the leader.
	Version string
	// Evaluation is how the operations evaluate modules and stacks.
	Evaluation RiggerEvaluationInfo
	// Fetch bounds what the servers fetch of a git repository.
	Fetch RiggerFetchInfo
}

// RiggerEvaluationInfo is how the operations of the servers evaluate
// modules and stacks, and the limits of the rigger block that bound them,
// with the defaults of the servers where none is set.
type RiggerEvaluationInfo struct {
	// Mode is RiggerEvaluationProcess.
	Mode string
	// MaxMemory is rigger.evaluation_max_memory in bytes: the memory of the
	// process of the evaluations. MemoryEnforced reports whether it holds
	// on the system of the leader (Linux); elsewhere only MaxTime and the
	// maximum stack bound that process.
	MaxMemory      int64
	MemoryEnforced bool
	// MaxTime is rigger.evaluation_max_time: the time one evaluation may
	// take before the server kills its process.
	MaxTime time.Duration
	// EngineMaxTime is the time limit of Rigger itself for one evaluation
	// (rigger.Limits.Duration, 30 s; not a setting): past it the engine
	// stops the evaluation with an error of its own, and the process goes
	// on. Whichever of EngineMaxTime and MaxTime is shorter ends an
	// evaluation first; with the defaults (30 s, 60 s) it is the engine,
	// and MaxTime holds for what the engine can't stop, such as the work
	// inside one step.
	EngineMaxTime time.Duration
	// MaxSteps is rigger.evaluation_max_steps: the steps of one evaluation.
	MaxSteps int
}

// RiggerFetchInfo are the limits of the fetcher of the servers
// (rigger.fetch_*), in force for one commit of a git repository.
type RiggerFetchInfo struct {
	TreeMaxBytes   int64
	FileMaxBytes   int64
	TreeMaxFiles   int
	MirrorMaxBytes int64
}

// riggerInfo returns the facts of Rigger on this server.
func (s *Server) riggerInfo() RiggerInfo {
	process := riggerProcessDefaults(s.config.RiggerProcessLimits)
	engine := riggerLimits(s.config.RiggerEvaluationSteps)
	fetch := riggerFetchLimits(s.config.RiggerFetchLimits)

	return RiggerInfo{
		Version: norcaversion.NorcaVersion,
		Evaluation: RiggerEvaluationInfo{
			Mode:           RiggerEvaluationProcess,
			MaxMemory:      process.Memory,
			MemoryEnforced: boundedproc.MemoryLimited,
			MaxTime:        process.Time,
			EngineMaxTime:  engine.Duration,
			MaxSteps:       engine.Steps,
		},
		Fetch: RiggerFetchInfo{
			TreeMaxBytes: fetch.TreeBytes, FileMaxBytes: fetch.FileBytes,
			TreeMaxFiles: fetch.TreeFiles, MirrorMaxBytes: fetch.MirrorBytes,
		},
	}
}

// Info answers with the facts of Rigger on the servers, from the leader. It
// needs read on releases in the namespace of the request: what a plan of a
// stack needs, whose evaluation the limits bound.
func (r *Rigger) Info(args *RiggerInfoRequest, reply *RiggerInfoResponse) (retErr error) {
	defer r.srv.recoverRigger("Rigger.Info", &retErr)

	authErr := r.srv.Authenticate(r.ctx, args)
	if done, err := r.srv.forward("Rigger.Info", args, args, reply); done {
		return err
	}

	if authErr != nil {
		return structs.ErrPermissionDenied
	}

	if err := r.srv.authorizeNamespaceObject(args, args.RequestNamespace(), structs.ReleaseKindRef, acl.ObjectCapabilityRead); err != nil {
		return err
	}

	reply.Info = r.srv.riggerInfo()
	reply.Index = max(1, r.srv.raft.AppliedIndex())

	return nil
}
