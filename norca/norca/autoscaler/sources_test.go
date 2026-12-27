// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// sourceFor returns an apm block that opens the source to the namespaces.
func sourceFor(name string, namespaces ...string) *PluginConfig {
	return &PluginConfig{
		Name: name, Driver: plugins.InternalAPMPrometheus, Namespaces: namespaces,
		Config: map[string]string{"address": "http://127.0.0.1:1"},
	}
}

func TestConfig_ValidateNamespaces(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name string
		apm  *PluginConfig
		err  string
	}{
		{"not set", sourceFor("prom"), ""},
		{"names and patterns", sourceFor("prom", "ops", "team-*"), ""},
		{"empty", &PluginConfig{Name: "prom", Driver: plugins.InternalAPMPrometheus, Namespaces: []string{}}, "must not be empty"},
		{"an empty name", sourceFor("prom", "ops", ""), "empty name"},
		{"usage of task groups", &PluginConfig{Name: "usage", Driver: plugins.InternalAPMNomad, Namespaces: []string{"ops"}}, "open to every namespace"},
		{"cluster gauges", &PluginConfig{Name: "norca", Driver: "norca", Namespaces: []string{"ops"}}, ""},
		{"cluster gauges, no namespaces", &PluginConfig{Name: "norca", Driver: "norca"}, "set only namespaces"},
		{"cluster gauges, another driver", sourceFor("norca", "ops"), "set only namespaces"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.APMs = []*PluginConfig{tc.apm}
			err := cfg.Validate()
			if tc.err == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.err)
		})
	}

	cfg := DefaultConfig()
	cfg.Strategies = []*PluginConfig{{Name: "aim", Driver: plugins.InternalStrategyTargetValue, Namespaces: []string{"ops"}}}
	must.ErrorContains(t, cfg.Validate(), "namespaces is a setting of the apm blocks")
}

// A job is refused when a check of its policy names a source that is not open
// to its namespace. The namespace is the one of the job, not one that the
// document of the policy names.
func TestValidatePolicy_SourceNamespaces(t *testing.T) {
	ci.Parallel(t)
	cfg := DefaultConfig()
	cfg.APMs = []*PluginConfig{
		sourceFor("prom", "ops", "team-*"), sourceFor("open"),
		{Name: "norca", Driver: "norca", Namespaces: []string{"ops"}},
	}
	must.NoError(t, cfg.Validate())

	for _, tc := range []struct {
		namespace, source, query, strategy string
		isDenied                           bool
	}{
		{"ops", "prom", "up", "target-value", false},
		{"team-a", "prom", "up", "target-value", false},
		{"dev", "prom", "up", "target-value", true},
		{"dev", "open", "up", "target-value", false},
		{"dev", "norca", "cluster.cpu_allocated", "target-value", true},
		{"ops", "norca", "cluster.cpu_allocated", "target-value", false},
		{"dev", "", "avg_cpu", "target-value", false},
		{"dev", "nomad-apm", "avg_cpu", "target-value", false},
		{"dev", "prom", "", "fixed-value", false}, // asks no source
	} {
		t.Run(tc.namespace+" "+tc.source+" "+tc.strategy, func(t *testing.T) {
			param := map[string]string{"target": "50"}
			if tc.strategy == "fixed-value" {
				param = map[string]string{"value": "3"}
			}
			p := &structs.ScalingPolicy{
				Target: map[string]string{
					structs.ScalingTargetNamespace: tc.namespace,
					structs.ScalingTargetJob:       "api",
					structs.ScalingTargetGroup:     "web",
				},
				Policy: map[string]any{"target": []any{map[string]any{"nomad-target": []any{map[string]any{"Namespace": "ops"}}}}},
				Checks: []*structs.ScalingCheck{{
					Name: "load", Source: tc.source, Query: tc.query, Strategy: tc.strategy, StrategyConfig: param,
				}},
			}
			err := ValidatePolicy(p, cfg)
			if !tc.isDenied {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, fmt.Sprintf("check[load]: the source %q is not open to the namespace %q", tc.source, tc.namespace))
		})
	}
}

// A stored policy whose source was closed to its namespace is not evaluated
// against it: the check has failed, its status says why, and the log tells it
// once.
func TestRunner_SourceClosedToStoredPolicy(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct{ onCheckError, outcome string }{
		{"", OutcomeHeld},
		{"fail", OutcomeError},
	} {
		t.Run("on_check_error "+tc.onCheckError, func(t *testing.T) {
			doc := targetValuePolicy(map[string]any{
				"target": []any{map[string]any{"nomad-target": []any{map[string]any{"Namespace": "ops"}}}},
			})
			if tc.onCheckError != "" {
				doc["on_check_error"] = tc.onCheckError
			}
			h := newHarness(t, structs.ScalingPolicyEngineBuiltin, doc, func(c *Config) {
				c.APMs = []*PluginConfig{sourceFor("fake", "ops")}
			})
			asked := false
			h.apm.valueFn = func() float64 { asked = true; return 100 }
			var log bytes.Buffer
			h.runner.logger = hclog.New(&hclog.LoggerOptions{Level: hclog.Info, Output: &log})
			h.runner.handles = map[string]*policyHandle{}
			h.sync()

			for range 3 {
				err := h.evaluate()
				h.runner.finish(evalResult{id: h.policyID(), err: err})
			}
			must.False(t, asked)
			must.SliceEmpty(t, h.scaler.requests())
			status := h.runner.status.get(h.policyID())
			must.Eq(t, tc.outcome, status.Outcome)
			must.StrContains(t, status.Message, `the source "fake" is not open to the namespace "default"`)
			must.Eq(t, 1, strings.Count(log.String(), "is not open to the namespace"), must.Sprint(log.String()))
		})
	}
}

// A policy has at most MaxChecks checks. A stored one with more goes on.
func TestValidatePolicy_MaxChecks(t *testing.T) {
	ci.Parallel(t)
	policy := func(n int) *structs.ScalingPolicy {
		p := &structs.ScalingPolicy{}
		for i := range n {
			p.Checks = append(p.Checks, &structs.ScalingCheck{
				Name: fmt.Sprintf("c%d", i), Query: "avg_cpu", Strategy: "target-value", StrategyConfig: map[string]string{"target": "50"},
			})
		}
		return p
	}
	must.NoError(t, ValidatePolicy(policy(20), DefaultConfig()))
	must.ErrorContains(t, ValidatePolicy(policy(21), DefaultConfig()), "policy has 21 checks, at most 20 are allowed")
	must.NoError(t, validatePolicy(policy(21), DefaultConfig(), false))
}
