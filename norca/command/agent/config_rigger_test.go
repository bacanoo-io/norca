// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/rigger/fetch"
	"github.com/shoenig/test/must"
)

// parseRiggerConfig parses a configuration file with the content hcl.
func parseRiggerConfig(t *testing.T, hcl string) (*Config, error) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "rigger.hcl")
	must.NoError(t, os.WriteFile(path, []byte(hcl), 0o600))

	return ParseConfigFile(path)
}

func TestConfig_Rigger_Parse(t *testing.T) {
	ci.Parallel(t)

	parsed, err := parseRiggerConfig(t, `
server {
  enabled = true
  rigger {
    fetch_tree_max_bytes = "2GiB"
    fetch_file_max_bytes = "64MiB"
    fetch_tree_max_files = 5000
    fetch_mirror_max_bytes = "512MiB"
    evaluation_max_steps = 5000
    evaluation_max_memory = "512MiB"
    evaluation_max_time = "90s"
  }
}`)
	must.NoError(t, err)

	c := DefaultConfig().Merge(parsed)
	must.Eq(t, "2GiB", c.Server.Rigger.FetchTreeMaxBytes)
	must.Eq(t, "64MiB", c.Server.Rigger.FetchFileMaxBytes)
	must.Eq(t, 5000, c.Server.Rigger.FetchTreeMaxFiles)
	must.Eq(t, "512MiB", c.Server.Rigger.FetchMirrorMaxBytes)
	must.Eq(t, 5000, c.Server.Rigger.EvaluationMaxSteps)
	must.Eq(t, "512MiB", c.Server.Rigger.EvaluationMaxMemory)
	must.Eq(t, "90s", c.Server.Rigger.EvaluationMaxTime)

	blocks, err := convertNorcaServerBlocks(c.Server, c.Ports)
	must.NoError(t, err)
	must.Eq(t, fetch.Limits{TreeBytes: 2 << 30, FileBytes: 64 << 20, TreeFiles: 5000, MirrorBytes: 512 << 20}, blocks.riggerFetchLimits)
	must.Eq(t, 5000, blocks.riggerEvaluationSteps)
	must.Eq(t, norca.RiggerProcessLimits{Memory: 512 << 20, Time: 90 * time.Second}, blocks.riggerProcessLimits)

	// A size without a unit is a number of bytes, with or without quotes.
	parsed, err = parseRiggerConfig(t, `server { rigger { fetch_tree_max_bytes = 4096  fetch_file_max_bytes = "512" } }`)
	must.NoError(t, err)

	limits, err := parsed.Server.Rigger.fetchLimits()
	must.NoError(t, err)
	must.Eq(t, fetch.Limits{TreeBytes: 4096, FileBytes: 512}, limits)

	// Unknown keys are refused.
	_, err = parseRiggerConfig(t, `server { rigger { fetch_max_bytes = "1GiB" } }`)
	must.ErrorContains(t, err, "fetch_max_bytes")
}

// Without a rigger block, and for every limit that is not set or is zero,
// the block sets no limit: the server takes its default.
func TestConfig_Rigger_Defaults(t *testing.T) {
	ci.Parallel(t)

	blocks, err := convertNorcaServerBlocks(DefaultConfig().Server, nil)
	must.NoError(t, err)
	must.Eq(t, fetch.Limits{}, blocks.riggerFetchLimits)
	must.Eq(t, 0, blocks.riggerEvaluationSteps)
	must.Eq(t, norca.RiggerProcessLimits{}, blocks.riggerProcessLimits)

	// The memory and the time of the evaluation process: not set, or 0,
	// is the default of the server.
	for _, block := range []*RiggerConfig{nil, {}, {EvaluationMaxMemory: "0", EvaluationMaxTime: "0s"}} {
		limits, err := block.processLimits()
		must.NoError(t, err)
		must.Eq(t, norca.RiggerProcessLimits{}, limits)
	}

	tests := []struct {
		name     string
		block    *RiggerConfig
		expected fetch.Limits
	}{
		{name: "no block", block: nil},
		{name: "an empty block", block: &RiggerConfig{}},
		{name: "zero", block: &RiggerConfig{FetchTreeMaxBytes: "0", FetchFileMaxBytes: "0", FetchTreeMaxFiles: 0}},
		{
			name:     "one limit set",
			block:    &RiggerConfig{FetchFileMaxBytes: "8MiB"},
			expected: fetch.Limits{FileBytes: 8 << 20},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limits, err := tt.block.fetchLimits()
			must.NoError(t, err)
			must.Eq(t, tt.expected, limits)
		})
	}
}

// A later file sets the limits it names and keeps the others.
func TestConfig_Rigger_Merge(t *testing.T) {
	ci.Parallel(t)

	first, err := parseRiggerConfig(t, `server { rigger { fetch_tree_max_bytes = "2GiB"  fetch_tree_max_files = 5000 } }`)
	must.NoError(t, err)

	second, err := parseRiggerConfig(t, `server { rigger { fetch_file_max_bytes = "8MiB"  fetch_tree_max_files = 7  fetch_mirror_max_bytes = "1GiB"  evaluation_max_steps = 9  evaluation_max_time = "2m" } }`)
	must.NoError(t, err)

	third, err := parseRiggerConfig(t, `server { rigger { evaluation_max_memory = "2GiB" } }`)
	must.NoError(t, err)

	// A file without the block keeps it.
	none, err := parseRiggerConfig(t, `server { enabled = true }`)
	must.NoError(t, err)

	c := DefaultConfig().Merge(first).Merge(second).Merge(third).Merge(none)
	must.Eq(t, &RiggerConfig{
		FetchTreeMaxBytes: "2GiB", FetchFileMaxBytes: "8MiB", FetchTreeMaxFiles: 7, FetchMirrorMaxBytes: "1GiB", EvaluationMaxSteps: 9,
		EvaluationMaxMemory: "2GiB", EvaluationMaxTime: "2m",
	}, c.Server.Rigger)

	blocks, err := convertNorcaServerBlocks(c.Server, c.Ports)
	must.NoError(t, err)
	must.Eq(t, fetch.Limits{TreeBytes: 2 << 30, FileBytes: 8 << 20, TreeFiles: 7, MirrorBytes: 1 << 30}, blocks.riggerFetchLimits)
	must.Eq(t, 9, blocks.riggerEvaluationSteps)
	must.Eq(t, norca.RiggerProcessLimits{Memory: 2 << 30, Time: 2 * time.Minute}, blocks.riggerProcessLimits)

	// The merge and the copy do not share the blocks they are made of.
	must.Eq(t, "", first.Server.Rigger.FetchFileMaxBytes)
	must.Eq(t, 5000, first.Server.Rigger.FetchTreeMaxFiles)

	copied := c.Server.Copy()
	must.Eq(t, c.Server.Rigger, copied.Rigger)

	copied.Rigger.FetchTreeMaxFiles = 1
	must.Eq(t, 7, c.Server.Rigger.FetchTreeMaxFiles)

	var unset *RiggerConfig
	must.Nil(t, unset.Copy())
	must.Nil(t, unset.Merge(nil))
	must.Eq(t, &RiggerConfig{FetchTreeMaxFiles: 3}, unset.Merge(&RiggerConfig{FetchTreeMaxFiles: 3}))
	must.Eq(t, &RiggerConfig{FetchTreeMaxFiles: 3}, (&RiggerConfig{FetchTreeMaxFiles: 3}).Merge(nil))
}

// A limit that is not a size, or is negative, is an error of the
// configuration: of the block, of config validate and of the start of the
// server.
func TestConfig_Rigger_Invalid(t *testing.T) {
	ci.Parallel(t)

	tests := []struct {
		name     string
		block    *RiggerConfig
		expected string
	}{
		{
			name:     "the bytes of a tree are not a size",
			block:    &RiggerConfig{FetchTreeMaxBytes: "lots"},
			expected: "rigger.fetch_tree_max_bytes must be a size that is not negative, not lots",
		},
		{
			name:     "the bytes of a tree are negative",
			block:    &RiggerConfig{FetchTreeMaxBytes: "-1GiB"},
			expected: "rigger.fetch_tree_max_bytes must be a size that is not negative, not -1GiB",
		},
		{
			name:     "the bytes of a tree are past what a server counts",
			block:    &RiggerConfig{FetchTreeMaxBytes: "9EiB"},
			expected: "rigger.fetch_tree_max_bytes must be a size that is not negative, not 9EiB",
		},
		{
			name:     "the bytes of a mirror are negative",
			block:    &RiggerConfig{FetchMirrorMaxBytes: "-1MiB"},
			expected: "rigger.fetch_mirror_max_bytes must be a size that is not negative, not -1MiB",
		},
		{
			name:     "the bytes of a file are not a size",
			block:    &RiggerConfig{FetchFileMaxBytes: "1 gigabyte of files"},
			expected: "rigger.fetch_file_max_bytes must be a size that is not negative, not 1 gigabyte of files",
		},
		{
			name:     "the bytes of a file are negative",
			block:    &RiggerConfig{FetchFileMaxBytes: "-1"},
			expected: "rigger.fetch_file_max_bytes must be a size that is not negative, not -1",
		},
		{
			name:     "the files of a tree are negative",
			block:    &RiggerConfig{FetchTreeMaxFiles: -1},
			expected: "rigger.fetch_tree_max_files must not be negative, not -1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.block.fetchLimits()
			must.ErrorContains(t, err, tt.expected)

			_, err = convertNorcaServerBlocks(&ServerConfig{Rigger: tt.block}, nil)
			must.ErrorContains(t, err, "invalid server rigger configuration: "+tt.expected)
		})
	}

	// The steps of an evaluation are not negative.
	steps := &RiggerConfig{EvaluationMaxSteps: -1}
	_, err := steps.evaluationSteps()
	must.ErrorContains(t, err, "rigger.evaluation_max_steps must not be negative, not -1")

	_, err = convertNorcaServerBlocks(&ServerConfig{Rigger: steps}, nil)
	must.ErrorContains(t, err, "invalid server rigger configuration: rigger.evaluation_max_steps must not be negative, not -1")

	// The memory of the evaluation process is a size, its time a duration;
	// neither is negative.
	process := []struct {
		name     string
		block    *RiggerConfig
		expected string
	}{
		{
			name:     "the memory is not a size",
			block:    &RiggerConfig{EvaluationMaxMemory: "plenty"},
			expected: "rigger.evaluation_max_memory must be a size that is not negative, not plenty",
		},
		{
			name:     "the memory is negative",
			block:    &RiggerConfig{EvaluationMaxMemory: "-1GiB"},
			expected: "rigger.evaluation_max_memory must be a size that is not negative, not -1GiB",
		},
		{
			name:     "the memory is past what a server counts",
			block:    &RiggerConfig{EvaluationMaxMemory: "9EiB"},
			expected: "rigger.evaluation_max_memory must be a size that is not negative, not 9EiB",
		},
		{
			name:     "the time is not a duration",
			block:    &RiggerConfig{EvaluationMaxTime: "a minute"},
			expected: "rigger.evaluation_max_time must be a duration that is not negative, not a minute",
		},
		{
			name:     "the time has no unit",
			block:    &RiggerConfig{EvaluationMaxTime: "60"},
			expected: "rigger.evaluation_max_time must be a duration that is not negative, not 60",
		},
		{
			name:     "the time is negative",
			block:    &RiggerConfig{EvaluationMaxTime: "-5s"},
			expected: "rigger.evaluation_max_time must be a duration that is not negative, not -5s",
		},
	}

	for _, tt := range process {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.block.processLimits()
			must.ErrorContains(t, err, tt.expected)

			_, err = convertNorcaServerBlocks(&ServerConfig{Rigger: tt.block}, nil)
			must.ErrorContains(t, err, "invalid server rigger configuration: "+tt.expected)
		})
	}

	// A negative number of a file is refused as config validate and the
	// start of the agent check it.
	for _, hcl := range []string{
		`server { enabled = true  rigger { fetch_tree_max_bytes = -1 } }`,
		`server { enabled = true  rigger { fetch_file_max_bytes = -1 } }`,
		`server { enabled = true  rigger { fetch_tree_max_files = -1 } }`,
		`server { enabled = true  rigger { evaluation_max_memory = "-1MiB" } }`,
		`server { enabled = true  rigger { evaluation_max_time = "-1s" } }`,
	} {
		parsed, err := parseRiggerConfig(t, hcl)
		must.NoError(t, err, must.Sprint(hcl))
		must.ErrorContains(t, validateNorcaBlocks(DefaultConfig().Merge(parsed)), "invalid server rigger configuration", must.Sprint(hcl))
	}
}

// The memory and the time of the evaluation process reach the configuration
// of the server; one that is not set stays zero, the default of a server.
func TestAgent_ServerConfig_RiggerProcessLimits(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name     string
		rigger   *RiggerConfig
		expected norca.RiggerProcessLimits
		err      string
	}{
		{name: "no block"},
		{
			name:     "both",
			rigger:   &RiggerConfig{EvaluationMaxMemory: "256MiB", EvaluationMaxTime: "15s"},
			expected: norca.RiggerProcessLimits{Memory: 256 << 20, Time: 15 * time.Second},
		},
		{
			name:     "the time only",
			rigger:   &RiggerConfig{EvaluationMaxTime: "1m30s"},
			expected: norca.RiggerProcessLimits{Time: 90 * time.Second},
		},
		{
			name:   "a negative time",
			rigger: &RiggerConfig{EvaluationMaxTime: "-1m"},
			err:    "invalid server rigger configuration: rigger.evaluation_max_time must be a duration that is not negative, not -1m",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conf := DevConfig(nil)
			must.NoError(t, conf.normalizeAddrs())

			conf.Server.Rigger = tc.rigger

			serverConf, err := convertServerConfig(conf)
			if tc.err != "" {
				must.ErrorContains(t, err, tc.err)

				return
			}

			must.NoError(t, err)
			must.Eq(t, tc.expected, serverConf.RiggerProcessLimits)
		})
	}
}
