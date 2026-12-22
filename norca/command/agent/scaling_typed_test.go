// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestApiScalingPolicyToStructs_Typed(t *testing.T) {
	ci.Parallel(t)

	ap := &api.ScalingPolicy{
		Max:                   pointer.Of(int64(10)),
		Engine:                "builtin",
		EvaluationInterval:    time.Minute,
		Cooldown:              2 * time.Minute,
		CooldownOnScaleUp:     time.Minute,
		OnCheckError:          "fail",
		ScaleDuringDeployment: api.ScaleDuringDeploymentUpOnly,
		Checks: []*api.ScalingCheck{{
			Name:           "cpu",
			Metric:         "norca.cpu",
			QueryWindow:    time.Minute,
			Strategy:       "target-value",
			StrategyConfig: map[string]string{"target": "70"},
		}},
	}
	p := ApiScalingPolicyToStructs(2, ap)
	must.Eq(t, time.Minute, p.EvaluationInterval)
	must.Eq(t, 2*time.Minute, p.Cooldown)
	must.Eq(t, time.Minute, p.CooldownOnScaleUp)
	must.Eq(t, structs.ScalingOnErrorFail, p.OnCheckError)
	must.Eq(t, structs.ScaleDuringDeploymentUpOnly, p.ScaleDuringDeployment)
	must.Eq(t, []*structs.ScalingCheck{{
		Name:           "cpu",
		Metric:         "norca.cpu",
		QueryWindow:    time.Minute,
		Strategy:       "target-value",
		StrategyConfig: map[string]string{"target": "70"},
	}}, p.Checks)

	// The API map is not shared with the server object.
	ap.Checks[0].StrategyConfig["target"] = "80"
	must.Eq(t, "70", p.Checks[0].StrategyConfig["target"])
}

// metric_scope and query_max_age go through the HTTP API, and one left out stays
// left out.
func TestApiScalingPolicyToStructs_MetricScope(t *testing.T) {
	ci.Parallel(t)

	var ap api.ScalingPolicy
	must.NoError(t, json.Unmarshal([]byte(
		`{"Max": 5, "Checks": [{"Name": "a", "MetricScope": "group", "QueryMaxAge": 600000000000}, {"Name": "b"}]}`), &ap))
	p := ApiScalingPolicyToStructs(1, &ap)
	must.Eq(t, structs.ScalingMetricScopeGroup, p.Checks[0].MetricScope)
	must.Eq(t, "", p.Checks[1].MetricScope)
	must.Eq(t, 10*time.Minute, p.Checks[0].QueryMaxAge)
	must.Eq(t, 0, p.Checks[1].QueryMaxAge)

	out, err := json.Marshal(ap.Checks[1])
	must.NoError(t, err)
	must.StrNotContains(t, string(out), "MetricScope")
	must.StrNotContains(t, string(out), "QueryMaxAge")
}
