// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"encoding/json"
	"testing"

	"github.com/shoenig/test/must"
)

// TestGenerate checks that a seed always means the same events, that they
// survive being stored as JSON, and that they stay within the configuration.
func TestGenerate(t *testing.T) {
	cfg := DefaultConfig()
	kinds, features := map[Kind]int{}, map[string]int{}
	for seed := range uint64(500) {
		sc := Generate(seed, cfg)
		must.Eq(t, sc, Generate(seed, cfg))
		data, err := json.Marshal(sc)
		must.NoError(t, err)
		var back Scenario
		must.NoError(t, json.Unmarshal(data, &back))
		must.Eq(t, sc.String(), back.String())

		nodes, jobs := 0, map[string]bool{}
		for i, e := range sc.Events {
			kinds[e.Kind]++
			if e.Node != nil && nodes == i {
				nodes++
			}
			if e.Job == nil {
				continue
			}
			jobs[e.Job.Name] = true
			_, err := e.Job.Build()
			must.NoError(t, err)
			countFeatures(features, e.Job)
		}
		must.Between(t, cfg.Nodes[0], nodes, cfg.Nodes[1]+cfg.Events)
		must.LessEq(t, cfg.Jobs[1], len(jobs))
	}
	for _, cfg := range []Config{InterruptConfig(), BatchRulesConfig(), CanaryConfig(), CutOffConfig()} {
		for seed := range uint64(100) {
			for _, e := range Generate(seed, cfg).Events {
				kinds[e.Kind]++
				if e.Job != nil {
					countFeatures(features, e.Job)
				}
			}
		}
	}
	for kind := range handlers {
		must.Positive(t, kinds[kind], must.Sprintf("no event %s", kind))
	}
	for _, name := range []string{
		"cores", "devices", "static port", "dynamic port", "disk", "sidecar", "constraint", "affinity", "even spread", "target spread",
		"distinct_hosts", "distinct_property", "separate", "colocate", "preferred", "update", "reschedule", "pool", "quota",
		"max_client_disconnect", "stop_after_client_disconnect", "update with a disconnect rule",
		"service", "batch", "system", "sysbatch", "groups",
		"interrupted = fail", "not preemptible", "kill_exit_done", "kill_timeout", "canary",
	} {
		must.Positive(t, features[name], must.Sprintf("no job with %s", name))
	}
}

func countFeatures(n map[string]int, j *JobSpec) {
	n[j.Type]++
	add := func(name string, yes bool) {
		if yes {
			n[name]++
		}
	}
	add("pool", j.Pool != "default")
	add("quota", j.Namespace == QuotaNamespace)
	add("groups", len(j.Groups) > 1)
	for _, g := range j.Groups {
		add("interrupted = fail", g.Hold)
		add("not preemptible", g.Protected)
		add("static port", len(g.StaticPorts) > 0)
		add("dynamic port", g.DynamicPorts > 0)
		add("disk", g.DiskMB > 0)
		add("affinity", len(g.Affinities) > 0)
		add("separate", len(g.Separate) > 0)
		add("colocate", len(g.Colocate) > 0)
		add("update", g.Update != nil)
		add("canary", g.Update != nil && g.Update.Canary > 0)
		add("reschedule", g.Reschedule != nil)
		add("update with a disconnect rule", g.Update != nil && (g.MaxDisconnect != 0 || g.StopAfter != 0))
		add("max_client_disconnect", g.MaxDisconnect != 0)
		add("stop_after_client_disconnect", g.StopAfter != 0)
		for _, r := range append(g.Separate, g.Colocate...) {
			add("preferred", r.Weight != 0)
		}
		for _, s := range g.Spreads {
			add("even spread", len(s.Targets) == 0)
			add("target spread", len(s.Targets) > 0)
		}
		for _, c := range g.Constraints {
			add("constraint", true)
			add(c.Op, true)
		}
		for _, task := range g.Tasks {
			add("cores", task.Cores > 0)
			add("devices", len(task.Devices) > 0)
			add("sidecar", task.Sidecar)
			add("kill_exit_done", task.ExitDone)
			add("kill_timeout", task.Kill != 0)
		}
	}
}

func TestSingleGroup(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Shape = SingleGroup
	spreads := 0
	for seed := range uint64(100) {
		for _, e := range Generate(seed, cfg).Events {
			if e.Job != nil {
				must.Len(t, 1, e.Job.Groups)
				must.SliceContains(t, []string{"service", "batch"}, e.Job.Type)
				spreads += len(e.Job.Groups[0].Spreads)
			}
		}
	}
	must.Positive(t, spreads)
}
