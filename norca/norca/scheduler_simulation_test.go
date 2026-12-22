// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// These tests run the scheduler simulation of the package simtest with the plan
// applier of this package. They set the random sources of the process, so none
// of them is parallel. The environment changes what TestSchedulerSimulation does:
//
//	NORCA_SCHED_SEED=n     runs the seed n of each shape 20 times
//	NORCA_SCHED_TIME=4m    runs random seeds of each shape for that long;
//	                       go test needs a larger -timeout
//	NORCA_SCHED_ALL=1      reports the open findings too
//
// NORCA_SCHED_RECORD=1 makes TestSchedulerSimulation_OpenFindings look for a
// short list of events for each open finding that has none.
const (
	simSeedEnv   = "NORCA_SCHED_SEED"
	simTimeEnv   = "NORCA_SCHED_TIME"
	simAllEnv    = "NORCA_SCHED_ALL"
	simRecordEnv = "NORCA_SCHED_RECORD"

	simOpenDir  = "../scheduler/simtest/testdata/open"
	simFixedDir = "../scheduler/simtest/testdata/fixed"
)

// simShape is a kind of cluster to run.
type simShape struct {
	name string

	// seeds is how many seeds the normal test runs.
	seeds int

	// limit ends the normal test on a slow machine, for example under the
	// race detector: it then has run fewer seeds.
	limit time.Duration

	config simtest.Config
}

func simShapes() []simShape {
	mixed := simtest.DefaultConfig()

	single := simtest.DefaultConfig()
	single.Shape = simtest.SingleGroup

	large := simtest.Config{Nodes: [2]int{5, 50}, Jobs: [2]int{1, 10}, Events: 200, Replays: 2}

	return []simShape{
		{"mixed", 600, 20 * time.Second, mixed},
		{"single-group", 300, 10 * time.Second, single},
		{"large", 10, 20 * time.Second, large},
		{"interrupted", 600, 20 * time.Second, simtest.InterruptConfig()},
	}
}

func TestSchedulerSimulation(t *testing.T) {
	for _, shape := range simShapes() {
		t.Run(shape.name, func(t *testing.T) {
			if os.Getenv(simAllEnv) == "" {
				shape.config.Known = simtest.OpenFindings()
			}
			r := simtest.NewRunner(t, shape.config, newSimApplier)
			start, known, ran := time.Now(), map[string]int{}, 0
			run := func(seed uint64) {
				ran++
				report := r.Run(simtest.Generate(seed, r.Config))
				for id, n := range report.Known {
					known[id] += n
				}
				if len(report.Violations) > 0 {
					explainSimulation(t, r, seed, report)
				}
			}

			if text := os.Getenv(simSeedEnv); text != "" {
				seed, err := strconv.ParseUint(text, 10, 64)
				must.NoError(t, err)
				for i := 0; i < 20 && !t.Failed(); i++ {
					run(seed)
				}
				return
			}
			if text := os.Getenv(simTimeEnv); text != "" {
				limit, err := time.ParseDuration(text)
				must.NoError(t, err)
				first := rand.Uint64N(1 << 40)
				for i := uint64(0); time.Since(start) < limit; i++ {
					run(first + i)
				}
				t.Logf("%d seeds from %d, open findings met: %v", ran, first, known)
				return
			}
			for seed := range uint64(shape.seeds) {
				if time.Since(start) > shape.limit {
					break
				}
				run(seed)
			}
			t.Logf("%d of %d seeds, open findings met: %v", ran, shape.seeds, known)
		})
	}
}

// explainSimulation fails the test, and logs a short list of events that breaks
// the same rule, as text and as JSON, with what the schedulers did.
func explainSimulation(t *testing.T, r *simtest.Runner, seed uint64, report simtest.Report) {
	t.Helper()
	first := report.Violations[0]
	t.Errorf("seed %d, event %d: %s\nrepeat it with %s=%d", seed, report.Step, first, simSeedEnv, seed)
	small := (&simtest.Shrink{Runner: r, Fails: simtest.OfKind(first.Kind()), Tries: 5, Budget: 5000, Until: time.Now().Add(20 * time.Second)}).Run(simtest.Generate(seed, r.Config))
	data, err := json.Marshal(small)
	must.NoError(t, err)
	t.Logf("shorter: %s", data)

	defer func() { r.Trace = nil }()
	for range 20 {
		var trace []string
		r.Trace = func(format string, args ...any) { trace = append(trace, fmt.Sprintf(format, args...)) }
		if found := r.Run(small).Violations; len(found) > 0 {
			t.Logf("%s\n%s", strings.Join(trace, "\n"), found[0])
			return
		}
	}
}

// withoutFinding returns a configuration in which only the other open findings
// are known.
func withoutFinding(id string) simtest.Config {
	cfg := simtest.DefaultConfig()
	cfg.Known = slices.DeleteFunc(simtest.OpenFindings(), func(f simtest.Finding) bool { return f.ID == id })
	return cfg
}

func readScenario(t *testing.T, path string) simtest.Scenario {
	t.Helper()
	data, err := os.ReadFile(path)
	must.NoError(t, err)
	var sc simtest.Scenario
	must.NoError(t, json.Unmarshal(data, &sc))
	return sc
}

// TestSchedulerSimulation_OpenFindings holds the list of the open findings to the
// truth: each still shows with its stored events when its exception is taken
// away. When this test fails after a fix, take the finding out of
// simtest.OpenFindings and move its file from testdata/open to testdata/fixed.
func TestSchedulerSimulation_OpenFindings(t *testing.T) {
	files := map[string]bool{}
	for _, f := range simtest.OpenFindings() {
		path := filepath.Join(simOpenDir, f.ID+".json")
		files[filepath.Base(path)] = true
		t.Run(f.ID, func(t *testing.T) {
			r := simtest.NewRunner(t, withoutFinding(f.ID), newSimApplier)
			shows := func(v check.Violation) bool {
				return slices.Contains(f.Kinds, v.Kind()) || slices.Contains(f.Kinds, v.Rule)
			}
			if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) && os.Getenv(simRecordEnv) != "" {
				recordFinding(t, r, path, shows)
			}
			sc := readScenario(t, path)
			for range 200 {
				if slices.ContainsFunc(r.Run(sc).Violations, shows) {
					return
				}
			}
			t.Errorf("%s (%s) does not show any more", f.ID, f.What)
		})
	}
	stored, err := filepath.Glob(filepath.Join(simOpenDir, "*.json"))
	must.NoError(t, err)
	for _, path := range stored {
		must.True(t, files[filepath.Base(path)], must.Sprintf("%s belongs to no open finding", path))
	}
}

// recordFinding looks for the first seed that shows the finding, and stores a
// short list of its events.
func recordFinding(t *testing.T, r *simtest.Runner, path string, shows func(check.Violation) bool) {
	t.Helper()
	for seed := range uint64(20_000) {
		sc := simtest.Generate(seed, r.Config)
		if !slices.ContainsFunc(r.Run(sc).Violations, shows) {
			continue
		}
		small := (&simtest.Shrink{Runner: r, Fails: shows, Tries: 6, Budget: 20_000, Until: time.Now().Add(time.Minute)}).Run(sc)
		data, err := json.MarshalIndent(small, "", "  ")
		must.NoError(t, err)
		must.NoError(t, os.WriteFile(path, append(data, '\n'), 0o644))
		t.Logf("seed %d", seed)
		return
	}
	t.Fatal("no seed shows it")
}

// TestSchedulerSimulation_FixedFindings runs the events of the findings that are
// fixed: none may come back.
func TestSchedulerSimulation_FixedFindings(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(simFixedDir, "*.json"))
	must.NoError(t, err)
	must.SliceNotEmpty(t, files)
	for _, path := range files {
		t.Run(strings.TrimSuffix(filepath.Base(path), ".json"), func(t *testing.T) {
			cfg := simtest.DefaultConfig()
			cfg.Known = simtest.OpenFindings()
			r := simtest.NewRunner(t, cfg, newSimApplier)
			sc := readScenario(t, path)
			for range 20 {
				must.SliceEmpty(t, r.Run(sc).Violations)
			}
		})
	}
}
