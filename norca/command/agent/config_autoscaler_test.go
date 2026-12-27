// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/shoenig/test/must"
)

func TestConfig_Autoscaler_ReportedTTLMax(t *testing.T) {
	ci.Parallel(t)

	parse := func(t *testing.T, block string) *AutoscalerConfig {
		t.Helper()
		path := filepath.Join(t.TempDir(), "server.hcl")
		must.NoError(t, os.WriteFile(path, []byte("server {\n  enabled = true\n  autoscaler {\n"+block+"\n  }\n}\n"), 0o600))
		c, err := ParseConfigFile(path)
		must.NoError(t, err)
		must.NotNil(t, c.Server.Autoscaler)
		return c.Server.Autoscaler
	}

	cfg, err := parse(t, `reported_ttl_max = "2m"`).toServerConfig()
	must.NoError(t, err)
	must.Eq(t, 2*time.Minute, cfg.ReportedTTLMax)

	// Not set: the default.
	cfg, err = parse(t, `enabled = true`).toServerConfig()
	must.NoError(t, err)
	must.Eq(t, autoscaler.DefaultReportedTTLMax, cfg.ReportedTTLMax)

	// Zero is refused, and the setting survives merging.
	_, err = parse(t, `reported_ttl_max = "0s"`).toServerConfig()
	must.ErrorContains(t, err, "reported_ttl_max")
	merged := DefaultConfig().Merge(&Config{Server: &ServerConfig{Autoscaler: parse(t, `reported_ttl_max = "3m"`)}})
	cfg, err = merged.Server.Autoscaler.toServerConfig()
	must.NoError(t, err)
	must.Eq(t, 3*time.Minute, cfg.ReportedTTLMax)
}

func TestConfig_Autoscaler_Parse(t *testing.T) {
	ci.Parallel(t)

	hcl := `
server {
  enabled = true
  autoscaler {
    enabled                     = true
    default_engine              = "builtin"
    min_eval_interval           = "15s"
    min_cooldown                = "20s"
    default_evaluation_interval = "30s"
    default_cooldown            = "2m"
    plugin_dir                  = "/opt/nomad/autoscaler-plugins"
    eval_workers                = 4
    rate_limit                  = 5
    rate_limit_burst            = 20
    settle_timeout              = "7m"
    hold_warn                   = "3m"
    metrics_window              = "10m"
    client_metrics_interval     = "15s"

    apm "prom" {
      driver = "prometheus"
      config {
        address = "http://prometheus:9090"
      }
    }

    apm "dd" {
      driver = "datadog"
      args   = ["-v"]
      config {
        dd_api_key = "abc"
      }
    }

    strategy "pid" {
      driver = "pid-strategy"
    }

    node_scaling {
      expander = "priority"
      interval = "20s"
      pool "edge" {
        expander  = "spread"
        max_nodes = 12
        max_step  = 3

        max_nodes_counts = "spec"
        balance          = false

        reserve_datacenter_loss = true
      }
    }
  }
}
`
	path := filepath.Join(t.TempDir(), "server.hcl")
	must.NoError(t, os.WriteFile(path, []byte(hcl), 0o600))

	c, err := ParseConfigFile(path)
	must.NoError(t, err)
	must.NotNil(t, c.Server.Autoscaler)

	cfg, err := c.Server.Autoscaler.toServerConfig()
	must.NoError(t, err)
	must.True(t, cfg.Enabled)
	must.Eq(t, "builtin", cfg.DefaultEngine)
	must.Eq(t, 15*time.Second, cfg.MinEvalInterval)
	must.Eq(t, 20*time.Second, cfg.MinCooldown)
	must.Eq(t, 30*time.Second, cfg.DefaultEvaluationInterval)
	must.Eq(t, 2*time.Minute, cfg.DefaultCooldown)
	must.Eq(t, "/opt/nomad/autoscaler-plugins", cfg.PluginDir)
	must.Eq(t, 4, cfg.EvalWorkers)
	must.Eq(t, 5.0, cfg.RateLimit)
	must.Eq(t, 20, cfg.RateLimitBurst)
	must.Eq(t, 7*time.Minute, cfg.SettleTimeout)
	must.Eq(t, 3*time.Minute, cfg.HoldWarn)
	must.Eq(t, 10*time.Minute, cfg.MetricsWindow)
	must.Eq(t, 15*time.Second, cfg.ClientMetricsInterval)
	must.Eq(t, &autoscaler.NodeScalingConfig{
		Expander: "priority", Interval: 20 * time.Second,
		Pools: map[string]*autoscaler.NodePoolScaling{"edge": {
			Expander: "spread", MaxNodes: 12, MaxStep: 3,
			MaxNodesCounts: autoscaler.MaxNodesCountsSpec, Balance: pointer.Of(false),
			ReserveDatacenterLoss: true,
		}},
	}, cfg.NodeScaling)
	must.Len(t, 2, cfg.APMs)
	must.Eq(t, &autoscaler.PluginConfig{
		Name:   "prom",
		Driver: "prometheus",
		Config: map[string]string{"address": "http://prometheus:9090"},
	}, cfg.APMs[0])
	must.Eq(t, &autoscaler.PluginConfig{
		Name:   "dd",
		Driver: "datadog",
		Args:   []string{"-v"},
		Config: map[string]string{"dd_api_key": "abc"},
	}, cfg.APMs[1])
	must.Eq(t, []*autoscaler.PluginConfig{{
		Name:   "pid",
		Driver: "pid-strategy",
		Config: map[string]string{},
	}}, cfg.Strategies)

	// The block survives merging with the default configuration.
	merged := DefaultConfig().Merge(c)
	cfg2, err := merged.Server.Autoscaler.toServerConfig()
	must.NoError(t, err)
	must.Eq(t, cfg, cfg2)
}

func TestConfig_Autoscaler_Defaults(t *testing.T) {
	ci.Parallel(t)

	var a *AutoscalerConfig
	cfg, err := a.toServerConfig()
	must.NoError(t, err)
	must.Eq(t, autoscaler.DefaultConfig(), cfg)
	must.True(t, cfg.Enabled)
	must.Eq(t, "builtin", cfg.DefaultEngine)
}

func TestConfig_Autoscaler_Invalid(t *testing.T) {
	ci.Parallel(t)

	cases := []*AutoscalerConfig{
		{DefaultEngine: "other"},
		{MinEvalInterval: "soon"},
		// External plugins need plugin_dir.
		{APMs: []*AutoscalerPluginConfig{{Name: "dd", Driver: "datadog"}}},
		{Strategies: []*AutoscalerPluginConfig{{Name: "pid"}}},
		{PluginDir: "/opt/p", Strategies: []*AutoscalerPluginConfig{{Name: "pid"}, {Name: "pid"}}},
	}
	for _, c := range cases {
		_, err := c.toServerConfig()
		must.Error(t, err)
	}

	// A built-in strategy reads its options from the check only: a config
	// block of it is refused, not dropped without a word (review finding
	// ASP-13).
	_, err := (&AutoscalerConfig{Strategies: []*AutoscalerPluginConfig{
		{Name: "tv", Driver: "target-value", Config: map[string]interface{}{"target": "50"}},
	}}).toServerConfig()
	must.ErrorContains(t, err, "takes no config block")
	_, err = (&AutoscalerConfig{Strategies: []*AutoscalerPluginConfig{{Name: "tv", Driver: "target-value"}}}).toServerConfig()
	must.NoError(t, err)

	// A strategy block named backlog would take the place of the built-in
	// backlog strategy, whichever driver it names.
	for _, driver := range []string{"backlog", "target-value", "pid"} {
		_, err = (&AutoscalerConfig{PluginDir: "/opt/p", Strategies: []*AutoscalerPluginConfig{
			{Name: "backlog", Driver: driver},
		}}).toServerConfig()
		must.ErrorContains(t, err, "backlog is a built-in strategy name")
	}

	// A strategy block named after a built-in strategy takes its place for
	// every check naming it: it must use that strategy's driver.
	for _, driver := range []string{"threshold", "pid"} {
		_, err = (&AutoscalerConfig{PluginDir: "/opt/p", Strategies: []*AutoscalerPluginConfig{
			{Name: "target-value", Driver: driver},
		}}).toServerConfig()
		must.ErrorContains(t, err, fmt.Sprintf(
			`strategy "target-value": target-value is a built-in strategy name; its block must use the driver "target-value", not %q`, driver))
	}
	for _, block := range []*AutoscalerPluginConfig{
		{Name: "target-value", Driver: "target-value"},
		{Name: "threshold"},
	} {
		_, err = (&AutoscalerConfig{Strategies: []*AutoscalerPluginConfig{block}}).toServerConfig()
		must.NoError(t, err)
	}

	// The norca source is the servers' own, the cluster gauges: an apm block
	// of that name would be ignored or, with the nomad-apm driver, take its
	// place for every check.
	for _, driver := range []string{"nomad-apm", "prometheus", "datadog"} {
		_, err = (&AutoscalerConfig{PluginDir: "/opt/p", APMs: []*AutoscalerPluginConfig{
			{Name: "norca", Driver: driver},
		}}).toServerConfig()
		must.ErrorContains(t, err, `apm "norca": norca is a built-in apm name; give the block another name`)
	}
}

// TestConfig_Autoscaler_NoAdvice checks that the advice mode is gone: its
// blocks are unknown keys of the autoscaler block.
func TestConfig_Autoscaler_NoAdvice(t *testing.T) {
	ci.Parallel(t)

	for _, body := range []string{
		`advice "workers-a" {
      pool       = "workers"
      datacenter = "dc-a"
      cpu        = 4000
      memory     = 8192
    }`,
		`advice_interval = "1m"`,
	} {
		hcl := "server {\n  enabled = true\n  autoscaler {\n    " + body + "\n  }\n}\n"
		path := filepath.Join(t.TempDir(), "server.hcl")
		must.NoError(t, os.WriteFile(path, []byte(hcl), 0o600))
		_, err := ParseConfigFile(path)
		must.ErrorContains(t, err, "advice")
	}
}

// The namespaces of an apm block reach the servers, also through a merge, and
// an empty list, which could mean nobody or everybody, is refused.
func TestConfig_Autoscaler_APMNamespaces(t *testing.T) {
	ci.Parallel(t)

	parse := func(t *testing.T, block string) (*autoscaler.Config, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "server.hcl")
		must.NoError(t, os.WriteFile(path, []byte("server {\n  enabled = true\n  autoscaler {\n"+block+"\n  }\n}\n"), 0o600))
		c, err := ParseConfigFile(path)
		must.NoError(t, err)
		return DefaultConfig().Merge(c).Server.Autoscaler.toServerConfig()
	}

	cfg, err := parse(t, `apm "prom" {
      driver     = "prometheus"
      namespaces = ["ops", "team-*"]
      config { address = "http://prometheus:9090" }
    }
    apm "norca" {
      namespaces = ["ops"]
    }`)
	must.NoError(t, err)
	must.Eq(t, []string{"ops", "team-*"}, cfg.APMs[0].Namespaces)
	must.Eq(t, []string{"ops"}, cfg.APMs[1].Namespaces)

	cfg, err = parse(t, `apm "prom" { driver = "prometheus" }`)
	must.NoError(t, err)
	must.Nil(t, cfg.APMs[0].Namespaces)

	_, err = parse(t, `apm "prom" {
      driver     = "prometheus"
      namespaces = []
    }`)
	must.ErrorContains(t, err, `apm "prom": namespaces must not be empty`)
}
