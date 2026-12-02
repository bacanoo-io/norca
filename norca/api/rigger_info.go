// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import "time"

// RiggerEvaluationProcess is the mode of the evaluations of servers that run
// the operations of Rigger in a process of their own: a stack overflow or an
// allocation past the memory of that process fails the operation, not the
// server.
const RiggerEvaluationProcess = "process"

// RiggerInfo is what the servers tell a client of the operations of Rigger:
// how they evaluate modules and stacks, within which limits, and their
// version. The leader answers: it runs the operations.
type RiggerInfo struct {
	// Version is the version of Norca of the leader.
	Version string
	// Evaluation is how the operations evaluate modules and stacks.
	Evaluation RiggerEvaluationInfo
	// Fetch bounds what the servers fetch of a git repository.
	Fetch RiggerFetchInfo
}

// RiggerEvaluationInfo is how the operations of the servers evaluate
// modules and stacks, and the limits of their rigger block, with the
// defaults of the servers where none is set.
type RiggerEvaluationInfo struct {
	// Mode is RiggerEvaluationProcess.
	Mode string
	// MaxMemory is rigger.evaluation_max_memory in bytes. MemoryEnforced
	// reports whether it holds on the system of the leader (Linux);
	// elsewhere only MaxTime bounds the process of the evaluations.
	MaxMemory      int64
	MemoryEnforced bool
	// MaxTime is rigger.evaluation_max_time: the time one evaluation may
	// take before the server kills its process.
	MaxTime time.Duration
	// EngineMaxTime is the time limit of Rigger itself for one evaluation
	// (30 s, not a setting): past it the engine stops the evaluation with an
	// error of its own. Whichever of EngineMaxTime and MaxTime is shorter
	// ends an evaluation first; with the defaults (30 s, 60 s) the engine.
	EngineMaxTime time.Duration
	// MaxSteps is rigger.evaluation_max_steps.
	MaxSteps int
}

// RiggerFetchInfo are the limits of the fetcher of the servers
// (rigger.fetch_*) for one commit of a git repository.
type RiggerFetchInfo struct {
	TreeMaxBytes   int64
	FileMaxBytes   int64
	TreeMaxFiles   int
	MirrorMaxBytes int64
}

// Info returns the facts of Rigger on the servers. It needs read on
// releases (rigger.norca.io/Release) in the namespace of the query.
func (r *Rigger) Info(q *QueryOptions) (*RiggerInfo, *QueryMeta, error) {
	var out RiggerInfo

	qm, err := r.client.query("/v1/rigger/info", &out, q)
	if err != nil {
		return nil, nil, err
	}

	return &out, qm, nil
}
