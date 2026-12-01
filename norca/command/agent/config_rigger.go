// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/rigger/fetch"
	"github.com/dustin/go-humanize"
)

// RiggerConfig is the server's rigger block: the limits of what Rigger
// fetches and evaluates on the servers. A server fetches the git repositories its users
// name (registries, and the modules and stacks of an install), and writes
// the tree of the commit it reads into <data_dir>/server/rigger/cache. The limits
// bound one fetched commit, and what one clone or fetch writes into the
// mirror of a repository (its history); a commit or a mirror past one of
// them is not written, and the sync or the install that asked for it fails
// with the limit and its setting in its error. A limit that is not set, or
// is 0, is the default of a server (a tree of 1GiB, a file of 128MiB,
// 100000 files, 1GiB into a mirror); a negative one is an error of the
// configuration. The steps of one evaluation of a module or a stack (a
// call of a function, an item a for expression iterates over) are bounded
// too, 1000000 unless evaluation_max_steps sets another number; an
// evaluation past it fails with the setting in its error. A server evaluates
// the modules and stacks of an operation (a plan or an apply of a stack, an
// install) in a process of its own, which it kills when one evaluation takes
// longer than evaluation_max_time (60s); on Linux the process may take
// evaluation_max_memory (1GiB) of memory beyond what it has when it starts.
// An evaluation past either fails its operation, which names the setting;
// the server goes on. (Rigger stops each evaluation itself after 30s, the
// variables and the module or stack being one each, and ends a process that
// has not answered within 75s, so a time above 75s changes nothing.) The
// servers read the block when they start.
//
//	rigger {
//	  fetch_tree_max_bytes   = "1GiB"
//	  fetch_file_max_bytes   = "128MiB"
//	  fetch_tree_max_files   = 100000
//	  fetch_mirror_max_bytes = "1GiB"
//	  evaluation_max_steps   = 1000000
//	  evaluation_max_memory  = "1GiB"
//	  evaluation_max_time    = "60s"
//	}
type RiggerConfig struct {
	// FetchTreeMaxBytes bounds the files of the tree of one fetched commit
	// together.
	FetchTreeMaxBytes string `hcl:"fetch_tree_max_bytes"`

	// FetchFileMaxBytes bounds one file of the tree of a fetched commit.
	FetchFileMaxBytes string `hcl:"fetch_file_max_bytes"`

	// FetchTreeMaxFiles bounds the number of files of the tree of one
	// fetched commit.
	FetchTreeMaxFiles int `hcl:"fetch_tree_max_files"`

	// FetchMirrorMaxBytes bounds what one clone or fetch writes into the
	// mirror of a repository.
	FetchMirrorMaxBytes string `hcl:"fetch_mirror_max_bytes"`

	// EvaluationMaxSteps bounds the steps of one evaluation of a module or
	// a stack.
	EvaluationMaxSteps int `hcl:"evaluation_max_steps"`

	// EvaluationMaxMemory bounds the memory of the process of the
	// evaluations of an operation (Linux only).
	EvaluationMaxMemory string `hcl:"evaluation_max_memory"`

	// EvaluationMaxTime bounds one evaluation in the process of the
	// evaluations: the server kills a process that takes longer.
	EvaluationMaxTime string `hcl:"evaluation_max_time"`

	// ExtraKeysHCL is used by hcl to surface unexpected keys
	ExtraKeysHCL []string `hcl:",unusedKeys" json:"-"`
}

func (r *RiggerConfig) Copy() *RiggerConfig {
	if r == nil {
		return nil
	}
	nr := *r
	nr.ExtraKeysHCL = slices.Clone(r.ExtraKeysHCL)
	return &nr
}

// Merge merges b into a copy of a.
func (a *RiggerConfig) Merge(b *RiggerConfig) *RiggerConfig {
	if a == nil {
		return b.Copy()
	}
	result := a.Copy()
	if b == nil {
		return result
	}
	if b.FetchTreeMaxBytes != "" {
		result.FetchTreeMaxBytes = b.FetchTreeMaxBytes
	}
	if b.FetchFileMaxBytes != "" {
		result.FetchFileMaxBytes = b.FetchFileMaxBytes
	}
	if b.FetchTreeMaxFiles != 0 {
		result.FetchTreeMaxFiles = b.FetchTreeMaxFiles
	}
	if b.FetchMirrorMaxBytes != "" {
		result.FetchMirrorMaxBytes = b.FetchMirrorMaxBytes
	}
	if b.EvaluationMaxSteps != 0 {
		result.EvaluationMaxSteps = b.EvaluationMaxSteps
	}
	if b.EvaluationMaxMemory != "" {
		result.EvaluationMaxMemory = b.EvaluationMaxMemory
	}
	if b.EvaluationMaxTime != "" {
		result.EvaluationMaxTime = b.EvaluationMaxTime
	}
	return result
}

// fetchLimits converts the block into the limits of the fetcher of the
// server and validates it. A limit that is not set, or is 0, stays 0: the
// server takes its default for it (norca.Config.RiggerFetchLimits).
func (r *RiggerConfig) fetchLimits() (fetch.Limits, error) {
	var limits fetch.Limits
	if r == nil {
		return limits, nil
	}
	sizes := []struct {
		name  string
		value string
		field *int64
	}{
		{"fetch_tree_max_bytes", r.FetchTreeMaxBytes, &limits.TreeBytes},
		{"fetch_file_max_bytes", r.FetchFileMaxBytes, &limits.FileBytes},
		{"fetch_mirror_max_bytes", r.FetchMirrorMaxBytes, &limits.MirrorBytes},
	}
	for _, s := range sizes {
		if s.value == "" {
			continue
		}
		// A size has no sign: a negative one does not parse.
		v, err := humanize.ParseBytes(s.value)
		if err != nil || v > math.MaxInt64 {
			return fetch.Limits{}, fmt.Errorf("rigger.%s must be a size that is not negative, not %s", s.name, s.value)
		}
		*s.field = int64(v)
	}
	if r.FetchTreeMaxFiles < 0 {
		return fetch.Limits{}, fmt.Errorf("rigger.fetch_tree_max_files must not be negative, not %d", r.FetchTreeMaxFiles)
	}
	limits.TreeFiles = r.FetchTreeMaxFiles
	return limits, nil
}

// evaluationSteps is the bound of the steps of one evaluation; 0 when it is
// not set: the server takes the default of the library
// (norca.Config.RiggerEvaluationSteps).
func (r *RiggerConfig) evaluationSteps() (int, error) {
	if r == nil {
		return 0, nil
	}
	if r.EvaluationMaxSteps < 0 {
		return 0, fmt.Errorf("rigger.evaluation_max_steps must not be negative, not %d", r.EvaluationMaxSteps)
	}
	return r.EvaluationMaxSteps, nil
}

// processLimits converts the memory and the time of the evaluation process
// and validates them; one that is not set, or is 0, stays 0: the server
// takes its default for it (norca.Config.RiggerProcessLimits).
func (r *RiggerConfig) processLimits() (norca.RiggerProcessLimits, error) {
	var limits norca.RiggerProcessLimits
	if r == nil {
		return limits, nil
	}
	if r.EvaluationMaxMemory != "" {
		// A size has no sign: a negative one does not parse.
		v, err := humanize.ParseBytes(r.EvaluationMaxMemory)
		if err != nil || v > math.MaxInt64 {
			return norca.RiggerProcessLimits{}, fmt.Errorf("rigger.evaluation_max_memory must be a size that is not negative, not %s", r.EvaluationMaxMemory)
		}
		limits.Memory = int64(v)
	}
	if r.EvaluationMaxTime != "" {
		d, err := time.ParseDuration(r.EvaluationMaxTime)
		if err != nil || d < 0 {
			return norca.RiggerProcessLimits{}, fmt.Errorf("rigger.evaluation_max_time must be a duration that is not negative, not %s", r.EvaluationMaxTime)
		}
		limits.Time = d
	}
	return limits, nil
}
