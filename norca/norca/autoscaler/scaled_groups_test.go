// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func scaledTestPolicy(enabled bool, group string, checks ...*structs.ScalingCheck) *structs.ScalingPolicy {
	p := &structs.ScalingPolicy{
		Type:    structs.ScalingPolicyTypeHorizontal,
		Enabled: enabled,
		Checks:  checks,
	}
	if group != "" {
		p.Target = map[string]string{
			structs.ScalingTargetNamespace: "default",
			structs.ScalingTargetJob:       "web",
			structs.ScalingTargetGroup:     group,
		}
	}
	return p
}

func TestScaledGroupKeys(t *testing.T) {
	ci.Parallel(t)

	key := func(ns, job, group string) metricsstore.GroupKey {
		return metricsstore.GroupKey{Namespace: ns, Job: job, Group: group}
	}

	external := scaledTestPolicy(true, "api")
	external.Engine = structs.ScalingPolicyEngineExternal
	external.Policy = map[string]any{"engine": "external"}

	customObject := scaledTestPolicy(true, "ctl")
	customObject.Target[structs.ScalingTargetJob] = "db"

	cluster := scaledTestPolicy(true, "")
	cluster.Type = "cluster"

	nodeGroup := scaledTestPolicy(true, "")
	nodeGroup.Target = map[string]string{structs.ScalingTargetNodeGroup: "workers"}

	taskPolicy := scaledTestPolicy(true, "api")
	taskPolicy.Target[structs.ScalingTargetTask] = "main"

	tests := []struct {
		name     string
		policy   *structs.ScalingPolicy
		expected []metricsstore.GroupKey
	}{
		{
			name:     "enabled horizontal policy",
			policy:   scaledTestPolicy(true, "api"),
			expected: []metricsstore.GroupKey{key("default", "web", "api")},
		},
		{
			name:   "disabled policy",
			policy: scaledTestPolicy(false, "api"),
		},
		{
			name:     "external engine",
			policy:   external,
			expected: []metricsstore.GroupKey{key("default", "web", "api")},
		},
		{
			name:     "custom object policy of a group",
			policy:   customObject,
			expected: []metricsstore.GroupKey{key("default", "db", "ctl")},
		},
		{
			name: "query naming another group",
			policy: scaledTestPolicy(true, "api", &structs.ScalingCheck{
				Name: "other", Query: "taskgroup_avg_cpu/other/web@default",
			}),
			expected: []metricsstore.GroupKey{key("default", "web", "api"), key("default", "web", "other")},
		},
		{
			name: "query naming the own group repeats nothing",
			policy: scaledTestPolicy(true, "api", &structs.ScalingCheck{
				Name: "own", Source: "nomad-apm", Query: "taskgroup_avg_cpu/api/web@default",
			}),
			expected: []metricsstore.GroupKey{key("default", "web", "api")},
		},
		{
			name: "metric naming a group of another namespace",
			policy: scaledTestPolicy(true, "api", &structs.ScalingCheck{
				Name: "app", Metric: "app.x/g2/j@prod",
			}),
			expected: []metricsstore.GroupKey{key("default", "web", "api"), key("prod", "j", "g2")},
		},
		{
			name: "the metric wins over the query",
			policy: scaledTestPolicy(true, "api", &structs.ScalingCheck{
				Name: "both", Metric: "norca.cpu", Query: "taskgroup_avg_cpu/other/web@default",
			}),
			expected: []metricsstore.GroupKey{key("default", "web", "api")},
		},
		{
			name: "alias of the nomad-apm",
			policy: scaledTestPolicy(true, "api", &structs.ScalingCheck{
				Name: "alias", Source: "usage", Query: "taskgroup_avg_cpu/other/web@default",
			}),
			expected: []metricsstore.GroupKey{key("default", "web", "api"), key("default", "web", "other")},
		},
		{
			name: "query of an APM that is not a nomad-apm",
			policy: scaledTestPolicy(true, "api", &structs.ScalingCheck{
				Name: "prom", Source: "prom", Query: "sum(rate(x[1m]))/other/web@default",
			}),
			expected: []metricsstore.GroupKey{key("default", "web", "api")},
		},
		{
			name: "query of another source is not read",
			policy: scaledTestPolicy(true, "api", &structs.ScalingCheck{
				Name: "prom", Source: "prometheus", Query: "sum(rate(x[1m]))/other/web@default",
			}),
			expected: []metricsstore.GroupKey{key("default", "web", "api")},
		},
		{
			name: "query that cannot be read",
			policy: scaledTestPolicy(true, "api", &structs.ScalingCheck{
				Name: "bad", Query: "taskgroup_avg_cpu/web",
			}),
			expected: []metricsstore.GroupKey{key("default", "web", "api")},
		},
		{
			name: "disabled policy with a check naming a group",
			policy: scaledTestPolicy(false, "api", &structs.ScalingCheck{
				Name: "other", Query: "taskgroup_avg_cpu/other/web@default",
			}),
		},
		{name: "cluster policy", policy: cluster},
		{name: "node group policy", policy: nodeGroup},
		{name: "task policy", policy: taskPolicy},
		{name: "nil policy", policy: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.APMs = []*PluginConfig{
				{Name: "usage", Driver: plugins.InternalAPMNomad},
				{Name: "prom", Driver: plugins.InternalAPMPrometheus},
			}
			got := ScaledGroupKeys(tt.policy, cfg.NomadAPMNames())
			if tt.expected == nil {
				must.SliceEmpty(t, got)
				return
			}
			must.Eq(t, tt.expected, got)
		})
	}
}

// TestCheckGroupRefs checks that every check naming a group through the
// suffix is returned with its name, in check order and also for a disabled
// policy, and that queries of other sources and broken suffixes name none.
func TestCheckGroupRefs(t *testing.T) {
	ci.Parallel(t)

	key := func(ns, job, group string) metricsstore.GroupKey {
		return metricsstore.GroupKey{Namespace: ns, Job: job, Group: group}
	}
	p := scaledTestPolicy(false, "api",
		&structs.ScalingCheck{Name: "own", Metric: "norca.cpu"},
		&structs.ScalingCheck{Name: "app", Metric: "app.orders/web/billing@other"},
		&structs.ScalingCheck{Name: "d2", Query: "taskgroup_avg_cpu-allocated/db/store@data"},
		&structs.ScalingCheck{Name: "alias", Source: "usage", Query: "reported.backlog/q/queue@ops"},
		&structs.ScalingCheck{Name: "prom", Source: "prom", Query: "x/y/z@hidden"},
		&structs.ScalingCheck{Name: "broken", Metric: "app.orders/web"},
		nil,
	)
	must.Eq(t, []CheckGroupRef{
		{Check: "app", Group: key("other", "billing", "web")},
		{Check: "d2", Group: key("data", "store", "db")},
		{Check: "alias", Group: key("ops", "queue", "q")},
	}, CheckGroupRefs(p, []string{plugins.InternalAPMNomad, "usage"}))
	must.SliceEmpty(t, CheckGroupRefs(nil, nil))

	// Whatever the source, for the check of a registration.
	must.Eq(t, []CheckGroupRef{
		{Check: "app", Group: key("other", "billing", "web")},
		{Check: "d2", Group: key("data", "store", "db")},
		{Check: "alias", Group: key("ops", "queue", "q")},
		{Check: "prom", Group: key("hidden", "z", "y")},
	}, SuffixedCheckGroupRefs(p))
}

// TestCheckGroupRefs_DocumentChecks checks that the checks of the policy
// document are read as the engines read them: when a typed field is set but
// no typed check (the built-in autoscaler then evaluates the document's
// checks), and next to typed checks (an external engine reads the
// document).
func TestCheckGroupRefs_DocumentChecks(t *testing.T) {
	ci.Parallel(t)

	key := func(ns, job, group string) metricsstore.GroupKey {
		return metricsstore.GroupKey{Namespace: ns, Job: job, Group: group}
	}
	doc := func(checks map[string]any) map[string]any {
		blocks := []any{}
		for name, body := range checks {
			blocks = append(blocks, map[string]any{name: []any{body}})
		}
		return map[string]any{"check": blocks}
	}

	mixed := scaledTestPolicy(true, "api")
	mixed.EvaluationInterval = 10 * time.Second
	mixed.Policy = doc(map[string]any{"app": map[string]any{"metric": "app.orders/web/billing@other"}})
	must.Eq(t, []CheckGroupRef{{Check: "app", Group: key("other", "billing", "web")}}, CheckGroupRefs(mixed, nil))
	must.Eq(t, []metricsstore.GroupKey{key("default", "web", "api"), key("other", "billing", "web")},
		ScaledGroupKeys(mixed, nil))

	both := scaledTestPolicy(true, "api", &structs.ScalingCheck{Name: "cpu", Metric: "norca.cpu"})
	both.Policy = doc(map[string]any{"d2": map[string]any{"query": "taskgroup_avg_cpu-allocated/db/store@data"}})
	must.Eq(t, []CheckGroupRef{{Check: "d2", Group: key("data", "store", "db")}}, SuffixedCheckGroupRefs(both))
	// The built-in autoscaler evaluates the typed check only: the group the
	// document names is not scaled by it.
	must.SliceEmpty(t, CheckGroupRefs(both, nil))
	must.Eq(t, []metricsstore.GroupKey{key("default", "web", "api")}, ScaledGroupKeys(both, nil))

	// A check of the typed policy derived from the document is read once.
	derived := scaledTestPolicy(true, "api")
	derived.Policy = doc(map[string]any{"app": map[string]any{"metric": "app.orders/web/billing@other"}})
	must.NoError(t, derived.FillTypedPolicy())
	must.Eq(t, []CheckGroupRef{{Check: "app", Group: key("other", "billing", "web")}}, SuffixedCheckGroupRefs(derived))
}

// TestCheckGroupRefs_TypedMetricAnySource checks that a typed built-in
// metric names its group whatever the source of its check, as it did before
// the checks were read through the evaluated policy.
func TestCheckGroupRefs_TypedMetricAnySource(t *testing.T) {
	ci.Parallel(t)

	other := metricsstore.GroupKey{Namespace: "other", Job: "billing", Group: "web"}
	p := scaledTestPolicy(true, "api",
		&structs.ScalingCheck{Name: "m", Source: "prom", Metric: "app.orders/web/billing@other"})
	must.Eq(t, []CheckGroupRef{{Check: "m", Group: other}}, CheckGroupRefs(p, nil))
	must.Eq(t, []metricsstore.GroupKey{{Namespace: "default", Job: "web", Group: "api"}, other},
		ScaledGroupKeys(p, nil))
}

// TestSuffixedCheckGroupRefs_MetricAndQuery checks that a check setting both
// a metric and a query is read for both, in the typed policy and in the
// document: an engine may read either.
func TestSuffixedCheckGroupRefs_MetricAndQuery(t *testing.T) {
	ci.Parallel(t)

	other := metricsstore.GroupKey{Namespace: "other", Job: "billing", Group: "web"}
	data := metricsstore.GroupKey{Namespace: "data", Job: "store", Group: "db"}

	typedQuery := scaledTestPolicy(true, "api", &structs.ScalingCheck{
		Name: "two", Metric: "norca.cpu", Query: "taskgroup_avg_cpu/web/billing@other"})
	must.Eq(t, []CheckGroupRef{{Check: "two", Group: other}}, SuffixedCheckGroupRefs(typedQuery))

	typedBoth := scaledTestPolicy(true, "api", &structs.ScalingCheck{
		Name: "two", Metric: "app.orders/web/billing@other", Query: "taskgroup_avg_cpu/db/store@data"})
	must.Eq(t, []CheckGroupRef{{Check: "two", Group: other}, {Check: "two", Group: data}},
		SuffixedCheckGroupRefs(typedBoth))

	document := scaledTestPolicy(true, "api")
	document.EvaluationInterval = 10 * time.Second
	document.Policy = map[string]any{"check": []any{map[string]any{"two": []any{map[string]any{
		"metric": "app.orders/web/billing@other",
		"query":  "taskgroup_avg_cpu/db/store@data",
	}}}}}
	must.Eq(t, []CheckGroupRef{{Check: "two", Group: data}, {Check: "two", Group: other}},
		SuffixedCheckGroupRefs(document))
}

// TestPolicyJobTargets checks that the task group target of a policy is the
// one the evaluated policy uses: a nomad target block in the policy document
// takes precedence over the Target the servers set, and the short queries of
// the checks are completed with it.
func TestPolicyJobTargets(t *testing.T) {
	ci.Parallel(t)

	withTarget := func(name string, cfg map[string]any) *structs.ScalingPolicy {
		p := scaledTestPolicy(true, "api")
		p.ID = "p1"
		p.Policy = map[string]any{
			"check": []any{map[string]any{"cpu": []any{map[string]any{"query": "avg_cpu"}}}},
		}
		if cfg != nil {
			p.Policy["target"] = []any{map[string]any{name: []any{cfg}}}
		}
		return p
	}

	own := withTarget("", nil)
	must.Eq(t, []JobTargetRef{{Namespace: "default", Job: "web", Group: "api"}}, PolicyJobTargets(own))

	foreign := withTarget("nomad", map[string]any{"Namespace": "other", "Job": "billing", "Group": "web"})
	must.Eq(t, []JobTargetRef{{Namespace: "other", Job: "billing", Group: "web"}}, PolicyJobTargets(foreign))

	// The evaluated policy reads that group.
	sp, _ := evaluatedPolicy(foreign, nil)
	pr := &processor{nomadAPMs: []string{plugins.InternalAPMNomad}}
	pr.canonicalizePolicy(&sp)
	must.Eq(t, "taskgroup_avg_cpu/web/billing@other", sp.Checks[0].Query)

	// Only the namespace set in the block: the job and group are the
	// server's.
	nsOnly := withTarget("nomad", map[string]any{"Namespace": "other"})
	must.Eq(t, []JobTargetRef{{Namespace: "other", Job: "web", Group: "api"}}, PolicyJobTargets(nsOnly))

	// A custom-object target is not a task group target.
	object := withTarget(TargetCustomObject, map[string]any{"kind": "db.example.com/PostgresCluster", "name": "pg"})
	must.SliceEmpty(t, PolicyJobTargets(object))
	must.SliceEmpty(t, PolicyJobTargets(nil))

	// Of several blocks the parser takes any one: each is returned, in
	// either block shape.
	several := withTarget("nomad", map[string]any{"Namespace": "other", "Job": "billing", "Group": "web"})
	several.Policy["target"] = []map[string]any{
		{TargetCustomObject: []any{map[string]any{"kind": "db.example.com/PostgresCluster", "name": "pg"}}},
		{"nomad": []any{map[string]any{"Namespace": "other", "Job": "billing", "Group": "web"}}},
	}
	must.Eq(t, []JobTargetRef{{Namespace: "other", Job: "billing", Group: "web"}}, PolicyJobTargets(several))
}

func TestSplitGroupSuffix(t *testing.T) {
	ci.Parallel(t)

	tests := []struct {
		name     string
		query    string
		expr     string
		key      metricsstore.GroupKey
		suffixed bool
		err      string
	}{
		{name: "no suffix", query: "norca.cpu", expr: "norca.cpu"},
		{
			name: "suffix", query: "taskgroup_avg_cpu/g/j@ns", expr: "taskgroup_avg_cpu",
			key: metricsstore.GroupKey{Namespace: "ns", Job: "j", Group: "g"}, suffixed: true,
		},
		{
			name: "job with an at sign", query: "m/g/a@b@ns", expr: "m",
			key: metricsstore.GroupKey{Namespace: "ns", Job: "a@b", Group: "g"}, suffixed: true,
		},
		{name: "one slash", query: "norca.cpu/web", err: "expected <query>"},
		{name: "no namespace", query: "m/g/j", err: "expected <query>"},
		{name: "empty namespace", query: "m/g/j@", err: "expected <query>"},
		{name: "empty job", query: "m/g/@ns", err: "expected <query>"},
		{name: "empty group", query: "m//j@ns", err: "expected <query>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expr, key, suffixed, err := SplitGroupSuffix(tt.query)
			if tt.err != "" {
				must.ErrorContains(t, err, tt.err)
				return
			}
			must.NoError(t, err)
			must.Eq(t, tt.expr, expr)
			must.Eq(t, tt.key, key)
			must.Eq(t, tt.suffixed, suffixed)
		})
	}
}
