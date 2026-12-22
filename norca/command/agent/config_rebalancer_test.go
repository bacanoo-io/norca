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
	"github.com/bacanoo-io/norca/norca/norca/rebalancer"
	"github.com/shoenig/test/must"
)

func parseRebalancerFile(t *testing.T, block string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "server.hcl")
	must.NoError(t, os.WriteFile(path, []byte("server {\n  enabled = true\n  rebalancer {\n"+block+"\n  }\n}\n"), 0o600))
	return ParseConfigFile(path)
}

func TestConfig_ParseRebalancer(t *testing.T) {
	ci.Parallel(t)

	c, err := parseRebalancerFile(t, `
    enabled                 = true
    dry_run                 = true
    interval                = "30s"
    fragmentation_threshold = 0.6
    max_score_loss          = 0
    node_pools              = ["web"]
    scope                   = "region"
`)
	must.NoError(t, err)
	must.NotNil(t, c.Server.Rebalancer)

	got, err := c.Server.Rebalancer.toServerConfig()
	must.NoError(t, err)

	want := rebalancer.DefaultConfig()
	want.Enabled = true
	want.DryRun = true
	want.Interval = 30 * time.Second
	want.FragmentationThreshold = 0.6
	want.MaxScoreLoss = 0
	want.NodePools = []string{"web"}
	want.Scope = rebalancer.ScopeRegion
	must.Eq(t, want, got)
}

// TestConfig_ParseRebalancer_UnknownKey checks that the parse refuses an
// unknown key of the block through ExtraKeysHCL, with the text of the
// unexpected keys check (its path lists the blocks innermost first).
func TestConfig_ParseRebalancer_UnknownKey(t *testing.T) {
	ci.Parallel(t)

	_, err := parseRebalancerFile(t, `intervall = "1m"`)
	must.EqError(t, err, "rebalancer.server unexpected keys intervall")

	_, err = parseRebalancerFile(t, "interval = \"1m\"\n    max_drains = 2")
	must.EqError(t, err, "rebalancer.server unexpected keys max_drains")
}

// TestConfig_ParseRebalancer_Trigger checks the key trigger in both formats of a
// configuration file.
func TestConfig_ParseRebalancer_Trigger(t *testing.T) {
	ci.Parallel(t)

	parse := func(t *testing.T, name, content string) (*rebalancer.Config, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		must.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		c, err := ParseConfigFile(path)
		must.NoError(t, err)
		return c.Server.Rebalancer.toServerConfig()
	}
	formats := map[string]string{
		"server.hcl":  `server { rebalancer { trigger = %q after_drain = %q } }`,
		"server.json": `{"server": [{"rebalancer": [{"trigger": %q, "after_drain": %q}]}]}`,
	}
	for name, format := range formats {
		for _, tc := range []struct{ trigger, afterDrain, err string }{
			{trigger: rebalancer.TriggerFragmentation, afterDrain: "ineligible"},
			{trigger: rebalancer.TriggerBlocked, afterDrain: "eligible"},
			{trigger: "always", afterDrain: "eligible", err: `rebalancer.trigger must be "fragmentation" or "blocked", not "always"`},
			{trigger: rebalancer.TriggerBlocked, afterDrain: "ineligible", err: `rebalancer.after_drain must be "eligible" with rebalancer.trigger = "blocked"`},
		} {
			t.Run(name+"/"+tc.trigger+"/"+tc.afterDrain, func(t *testing.T) {
				got, err := parse(t, name, fmt.Sprintf(format, tc.trigger, tc.afterDrain))
				if tc.err != "" {
					must.EqError(t, err, tc.err)
					return
				}
				must.NoError(t, err)
				must.Eq(t, tc.trigger, got.Trigger)
			})
		}
	}
}

func TestConfig_ParseRebalancer_NoBlock(t *testing.T) {
	ci.Parallel(t)

	var rc *RebalancerConfig
	got, err := rc.toServerConfig()
	must.NoError(t, err)
	must.Eq(t, rebalancer.DefaultConfig(), got)
	must.False(t, got.Enabled)
	must.Eq(t, 0.5, got.MaxScoreLoss)
	must.Eq(t, rebalancer.TriggerFragmentation, got.Trigger)

	blocks, err := convertNorcaServerBlocks(&ServerConfig{}, nil)
	must.NoError(t, err)
	must.Eq(t, rebalancer.DefaultConfig(), blocks.rebalancer)
}

func TestConfig_ParseRebalancer_BadDuration(t *testing.T) {
	ci.Parallel(t)

	c, err := parseRebalancerFile(t, `interval = "5x"`)
	must.NoError(t, err)
	_, err = c.Server.Rebalancer.toServerConfig()
	must.EqError(t, err, "rebalancer.interval can't parse time duration 5x")
}

func TestConfig_ParseRebalancer_Invalid(t *testing.T) {
	ci.Parallel(t)

	s := &ServerConfig{Rebalancer: &RebalancerConfig{MinPoolNodes: pointer.Of(1)}}
	_, err := convertNorcaServerBlocks(s, nil)
	must.Error(t, err)
	must.StrContains(t, err.Error(), "invalid server rebalancer configuration: ")
	must.StrContains(t, err.Error(), "rebalancer.min_pool_nodes must be at least 2, not 1")
}

func TestConfig_MergeRebalancer(t *testing.T) {
	ci.Parallel(t)

	a := &RebalancerConfig{
		Enabled:             pointer.Of(true),
		DryRun:              pointer.Of(true),
		MinImprovement:      pointer.Of(0.2),
		MaxScoreLoss:        pointer.Of(0.7),
		NodePools:           []string{"web"},
		NodeCooldown:        "1h",
		AfterDrain:          "ineligible",
		MaxConcurrentDrains: pointer.Of(2),
		Trigger:             "fragmentation",
	}
	b := &RebalancerConfig{
		DryRun:         pointer.Of(false),
		MinImprovement: pointer.Of(0.0),
		MaxScoreLoss:   pointer.Of(0.0),
	}
	m := a.Merge(b)
	must.False(t, *m.DryRun)
	must.Eq(t, 0.0, *m.MinImprovement)
	must.Eq(t, 0.0, *m.MaxScoreLoss)
	must.Eq(t, 0.7, *a.Merge(&RebalancerConfig{}).MaxScoreLoss)
	must.Eq(t, "blocked", a.Merge(&RebalancerConfig{Trigger: "blocked"}).Trigger)
	// Not set in the second file: kept.
	must.True(t, *m.Enabled)
	must.Eq(t, []string{"web"}, m.NodePools)
	must.Eq(t, "1h", m.NodeCooldown)
	must.Eq(t, "ineligible", m.AfterDrain)
	must.Eq(t, "fragmentation", m.Trigger)
	must.Eq(t, 2, *m.MaxConcurrentDrains)
	// The inputs are not changed.
	must.True(t, *a.DryRun)
	must.Eq(t, 0.2, *a.MinImprovement)

	// Copy is deep.
	cp := a.Copy()
	*cp.MaxScoreLoss = 9
	must.Eq(t, 0.7, *a.MaxScoreLoss)

	// The server config merges the block too.
	sa := &ServerConfig{Rebalancer: a}
	sm := sa.Merge(&ServerConfig{Rebalancer: b})
	must.False(t, *sm.Rebalancer.DryRun)
	must.Nil(t, (*RebalancerConfig)(nil).Merge(nil))
}
