// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// reviewDoc returns an enabled policy of 1 to 10 with the document doc, as
// JSON, on the group web of the job api.
func reviewDoc(doc []byte) (*structs.ScalingPolicy, error) {
	p := &structs.ScalingPolicy{
		ID: "p", Type: structs.ScalingPolicyTypeHorizontal, Min: 1, Max: 10, Enabled: true,
		Engine: structs.ScalingPolicyEngineBuiltin,
		Target: map[string]string{
			structs.ScalingTargetNamespace: "default", structs.ScalingTargetJob: "api", structs.ScalingTargetGroup: "web",
		},
	}
	return p, json.Unmarshal(doc, &p.Policy)
}

// reviewCompiler returns a runner that only compiles policies.
func reviewCompiler(t *testing.T) *runner {
	t.Helper()
	cfg := DefaultConfig()
	log := hclog.NewNullLogger()
	deps := &Deps{ObjectScaler: &fakeObjectScaler{}}
	host, err := newPluginHost(log, cfg, deps, nil)
	must.NoError(t, err)
	return newRunner(log, cfg, deps, time.Now, host)
}

// The evaluated policy of a document, field by field, against the reference of
// the policy (features/autoscaler/reference/policy). Both forms of a check
// give the same.
func TestReviewParser_Table(t *testing.T) {
	ci.Parallel(t)
	blocks := `{"evaluation_interval": "30s", "cooldown": "2m", "cooldown_on_scale_up": "90s", "on_check_error": "fail",
		"check": [
			{"b": [{"source": "nomad-apm", "query": "avg_cpu-allocated", "query_window": "5m", "query_window_offset": "10s", "group": "g",
				"on_error": "ignore", "strategy": [{"target-value": [{"target": 70.5, "max_scale_up": 3}]}]}]},
			{"a": [{"metric": "norca.memory", "query_window": "instant", "strategy": "target-value", "target": 1000000}]}
		]}`
	p, err := reviewDoc([]byte(blocks))
	must.NoError(t, err)
	must.NoError(t, ValidatePolicy(p, nil))
	c, err := reviewCompiler(t).compile(p)
	must.NoError(t, err)

	sp := c.policy
	must.Eq(t, 30*time.Second, sp.EvaluationInterval)
	must.Eq(t, 2*time.Minute, sp.Cooldown)
	must.Eq(t, 90*time.Second, sp.CooldownOnScaleUp)
	must.Eq(t, "fail", sp.OnCheckError)
	must.Eq(t, int64(1), sp.Min)
	must.Eq(t, int64(10), sp.Max)
	// The checks are in the order of their names.
	must.Len(t, 2, sp.Checks)
	a, b := sp.Checks[0], sp.Checks[1]
	must.Eq(t, []string{"a", "b"}, []string{a.Name, b.Name})
	must.True(t, a.QueryInstant)
	must.Eq(t, "nomad-apm", a.Source)
	must.Eq(t, "norca.memory", a.Query)
	must.Eq(t, "target-value", a.Strategy.Name)
	// A number of the document is a text of the strategy. A large one is
	// written with an exponent, which a float parameter reads.
	must.Eq(t, map[string]string{"target": "1e+06"}, a.Strategy.Config)
	must.Eq(t, "taskgroup_avg_cpu-allocated/web/api@default", b.Query)
	must.Eq(t, 5*time.Minute, b.QueryWindow)
	must.Eq(t, 10*time.Second, b.QueryWindowOffset)
	must.False(t, b.QueryInstant)
	must.Eq(t, "g", b.Group)
	must.Eq(t, "ignore", b.OnError)
	must.Eq(t, map[string]string{"target": "70.5", "max_scale_up": "3"}, b.Strategy.Config)
}

// What a document leaves out, from the reference: cooldown 5m, evaluation
// interval of the server, a window of 1 minute, no offset, 2 minutes for the
// cooldown of a scale up.
func TestReviewParser_Defaults(t *testing.T) {
	ci.Parallel(t)
	p, err := reviewDoc([]byte(`{"cooldown": "7m", "check": [{"c": [{"metric": "norca.cpu", "strategy": "target-value", "target": 70}]}]}`))
	must.NoError(t, err)
	c, err := reviewCompiler(t).compile(p)
	must.NoError(t, err)
	must.Eq(t, 7*time.Minute, c.policy.Cooldown)
	must.Eq(t, 2*time.Minute, c.policy.CooldownOnScaleUp)
	must.Eq(t, DefaultConfig().DefaultEvaluationInterval, c.policy.EvaluationInterval)
	must.Eq(t, time.Minute, c.policy.Checks[0].QueryWindow)
	must.Eq(t, 0, c.policy.Checks[0].QueryWindowOffset)

	p, err = reviewDoc([]byte(`{"check": [{"c": [{"metric": "norca.cpu", "strategy": "target-value", "target": 70}]}]}`))
	must.NoError(t, err)
	c, err = reviewCompiler(t).compile(p)
	must.NoError(t, err)
	must.Eq(t, DefaultConfig().DefaultCooldown, c.policy.Cooldown)
}

// Documents that must be refused at submission.
func TestReviewParser_Refused(t *testing.T) {
	ci.Parallel(t)
	for name, doc := range map[string]string{
		"check without body": `{"check": [{"c": [{}]}]}`,
		"cooldown a number":  `{"cooldown": 60, "check": [{"c": [{"metric": "norca.cpu", "strategy": "target-value", "target": 70}]}]}`,
		"window not a time":  `{"check": [{"c": [{"metric": "norca.cpu", "query_window": "1 minute", "strategy": "target-value", "target": 70}]}]}`,
		"negative window":    `{"check": [{"c": [{"metric": "norca.cpu", "query_window": "-1m", "strategy": "target-value", "target": 70}]}]}`,
		"no target":          `{"check": [{"c": [{"metric": "norca.cpu", "strategy": "target-value"}]}]}`,
		"target a list":      `{"check": [{"c": [{"metric": "norca.cpu", "strategy": "target-value", "target": [70]}]}]}`,
		"target not a value": `{"check": [{"c": [{"metric": "norca.cpu", "strategy": "target-value", "target": "NaN"}]}]}`,
		"two strategies":     `{"check": [{"c": [{"metric": "norca.cpu", "strategy": [{"target-value": [{"target": 1}]}, {"threshold": [{"delta": 1}]}]}]}]}`,
		"the same name":      `{"check": [{"c": [{"metric": "norca.cpu", "strategy": "target-value", "target": 1}]}, {"c": [{"metric": "norca.cpu", "strategy": "target-value", "target": 2}]}]}`,
		"no such strategy":   `{"check": [{"c": [{"metric": "norca.cpu", "strategy": "nothing"}]}]}`,
		"no such metric":     `{"check": [{"c": [{"metric": "norca.nothing", "strategy": "target-value", "target": 1}]}]}`,
		"check not a block":  `{"check": "c"}`,
	} {
		t.Run(name, func(t *testing.T) {
			p, err := reviewDoc([]byte(doc))
			must.NoError(t, err)
			must.Error(t, ValidatePolicy(p, nil))
		})
	}
}

// A cooldown of 0 is refused: it would become another one.
func TestReviewParser_CooldownOfZero(t *testing.T) {
	ci.Parallel(t)
	for doc, want := range map[string]string{
		`"cooldown": "10m", "cooldown_on_scale_up": "0s",`: "policy.cooldown_on_scale_up must be at least 10s, found 0",
		`"cooldown": "0",`:             "policy.cooldown must be at least 10s, found 0",
		`"evaluation_interval": "0s",`: "policy.evaluation_interval must be at least",
		`"cooldown": "10m",`:           "",
	} {
		p, err := reviewDoc([]byte("{" + doc + `"check": [{"c": [{"metric": "norca.cpu", "strategy": "target-value", "target": 70}]}]}`))
		must.NoError(t, err)
		if err := ValidatePolicy(p, nil); want == "" {
			must.NoError(t, err)
		} else {
			must.ErrorContains(t, err, want)
		}
		// One that was stored before is evaluated with the default, as it was.
		_, err = reviewCompiler(t).compile(p)
		must.NoError(t, err)
	}
}

// The leader evaluates only policies with the target nomad-target or custom-object. A
// policy with another one (a misspelled name, the target of an external
// autoscaler) is refused at submission, where the user sees it. Found by
// FuzzReviewPolicyDocument.
func TestReviewParser_UnknownTarget(t *testing.T) {
	ci.Parallel(t)
	p, err := reviewDoc([]byte(`{"target": [{"custom_object": [{"kind": "db.example.com/Pg", "name": "pg"}]}],
		"check": [{"c": [{"metric": "norca.cpu", "strategy": "target-value", "target": 70}]}]}`))
	must.NoError(t, err)
	_, err = reviewCompiler(t).compile(p)
	must.ErrorContains(t, err, "is not supported by the built-in autoscaler")
	must.ErrorContains(t, ValidatePolicy(p, nil), `policy.target: "custom_object" is not supported by the built-in autoscaler`)

	// Two blocks, one of them unknown, whatever their order in the map.
	p, err = reviewDoc([]byte(`{"target": [{"nomad-target": [{}]}, {"aws-asg": [{}]}],
		"check": [{"c": [{"metric": "norca.cpu", "strategy": "target-value", "target": 70}]}]}`))
	must.NoError(t, err)
	must.ErrorContains(t, ValidatePolicy(p, nil), `"aws-asg" is not supported`)
}

// FuzzReviewPolicyDocument gives any JSON object as the document of a policy.
//
//   - Nothing panics, and the document is not changed.
//   - Two conversions give the same policy.
//   - What submission accepts, the leader can evaluate: it compiles, it has a
//     check for every block, in the order of the names, and each strategy runs
//     on an ordinary value without an error of its configuration.
func FuzzReviewPolicyDocument(f *testing.F) {
	for _, doc := range []string{
		`{}`,
		`{"cooldown": "1m", "evaluation_interval": "30s", "check": [{"c": [{"metric": "norca.cpu", "strategy": "target-value", "target": 70}]}]}`,
		`{"check": [{"c": [{"source": "norca", "query": "cluster.cpu_used?dc=a", "strategy": [{"threshold": [{"lower_bound": 10, "delta": -1, "within_bounds_trigger": 1}]}]}]}]}`,
		`{"schedule": [{"start": "0 9 * * *", "duration": "8h"}], "check": [{"n": [{"strategy": "fixed-value", "value": 3}]}]}`,
		`{"check": [{"q": [{"metric": "reported.queue", "query_window": "instant", "strategy": "backlog", "target": 100}]}]}`,
	} {
		f.Add([]byte(doc))
	}
	strategies := reviewStrategies()
	f.Fuzz(func(t *testing.T, doc []byte) {
		p, err := reviewDoc(doc)
		if err != nil || p.Policy == nil {
			t.Skip()
		}
		before, err := json.Marshal(p.Policy)
		must.NoError(t, err)

		vErr := ValidatePolicy(p, nil)
		first, tp := evaluatedPolicy(p, DefaultConfig())
		second, _ := evaluatedPolicy(p, DefaultConfig())
		after, err := json.Marshal(p.Policy)
		must.NoError(t, err)
		must.Eq(t, string(before), string(after))
		if vErr != nil {
			return
		}
		must.Eq(t, first, second)
		if BoundsOnly(p) {
			return
		}

		names := make([]string, 0, len(first.Checks))
		for _, c := range first.Checks {
			names = append(names, c.Name)
		}
		must.Len(t, len(tp.Checks), names)
		must.True(t, sort.StringsAreSorted(names))
		must.Eq(t, len(parseBlocks(p.Policy["check"])), len(names))

		c, err := reviewCompiler(t).compile(p)
		if err != nil {
			t.Fatalf("submission accepts what the leader refuses: %v\n%s", err, doc)
		}
		must.GreaterEq(t, DefaultConfig().MinEvalInterval, c.policy.EvaluationInterval)
		for _, ch := range c.policy.Checks {
			must.Positive(t, ch.QueryWindow)
			ms := sdk.TimestampedMetrics{{Timestamp: reviewStart, Value: 42}}
			_, err := strategies[ch.Strategy.Name].Run(&sdk.ScalingCheckEvaluation{Metrics: ms, Check: ch, Action: &sdk.ScalingAction{}}, 4)
			if err != nil {
				t.Fatalf("submission accepts a strategy that cannot run: %v\n%s", err, doc)
			}
		}
	})
}
