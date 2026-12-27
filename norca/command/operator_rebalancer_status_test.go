// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"encoding/json"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/command/agent"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
)

func TestOperatorRebalancerStatusCommand(t *testing.T) {
	ci.Parallel(t)
	var _ cli.Command = &OperatorRebalancerStatusCommand{}

	s, client, addr := testServer(t, true, func(c *agent.Config) {
		c.Server.Rebalancer = &agent.RebalancerConfig{Enabled: pointer.Of(true)}
	})
	defer s.Shutdown()

	// The configuration of an agent cannot have an interval so short
	conf := *s.Agent.Server().GetConfig()
	settings := *conf.Rebalancer
	settings.Interval = 50 * time.Millisecond
	conf.Rebalancer = &settings
	must.NoError(t, s.Agent.Server().Reload(&conf))

	testutil.WaitForResult(func() (bool, error) {
		st, _, err := client.Operator().RebalancerStatus(nil)
		if err != nil {
			return false, err
		}
		if st.LastPass == nil {
			return false, fmt.Errorf("no pass yet")
		}
		return true, nil
	}, func(err error) { must.NoError(t, err) })

	ui := cli.NewMockUi()
	cmd := &OperatorRebalancerStatusCommand{Meta: Meta{Ui: ui}}
	must.Zero(t, cmd.Run([]string{"-address=" + addr}), must.Sprint(ui.ErrorWriter.String()))
	out := ui.OutputWriter.String()
	must.StrContains(t, out, "Mode")
	must.StrContains(t, out, "active")
	must.StrContains(t, out, "Fragmentation")
	must.StrContains(t, out, "Skips")
	must.StrNotContains(t, out, "[bold]")
	must.StrNotContains(t, out, "[reset]")

	ui = cli.NewMockUi()
	cmd = &OperatorRebalancerStatusCommand{Meta: Meta{Ui: ui}}
	must.Zero(t, cmd.Run([]string{"-address=" + addr, "-json"}))
	var decoded api.RebalancerStatus
	must.NoError(t, json.Unmarshal(ui.OutputWriter.Bytes(), &decoded))
	must.Eq(t, api.RebalancerModeActive, decoded.Mode)

	// With the rebalancer off, no pass has run.
	s2, _, addr2 := testServer(t, false, nil)
	defer s2.Shutdown()
	ui = cli.NewMockUi()
	cmd = &OperatorRebalancerStatusCommand{Meta: Meta{Ui: ui}}
	must.Zero(t, cmd.Run([]string{"-address=" + addr2}), must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), "No pass yet")
	must.StrContains(t, ui.OutputWriter.String(), "off")
}

func TestFormatRebalancerStatus(t *testing.T) {
	ci.Parallel(t)

	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	st := &api.RebalancerStatus{
		Server: "srv1",
		Mode:   api.RebalancerModeActive,
		Config: api.RebalancerSettings{
			Interval: time.Minute, MaxConcurrentDrains: 2, Scope: "datacenter",
			MaxScoreLoss: 0.5,
		},
		LastPass: &api.RebalancerPass{
			Time:     now.Add(-30 * time.Second),
			Duration: 12 * time.Millisecond,
			Error:    "boom",
			Fragmentation: []*api.RebalancerFragmentation{
				{NodePool: "default", Datacenter: "dc1", CPU: 0.5, Memory: 0.25, Max: 0.5},
			},
			Plans: []*api.RebalancerPlan{{
				NodeID: "n1", NodeName: "node-one", NodePool: "default", Datacenter: "dc1",
				Before: api.RebalancerFrag{Max: 0.7}, After: api.RebalancerFrag{Max: 0.565},
				Improvement: 0.35, Utilization: 0.2,
				Moves: []*api.RebalancerPlannedMove{{AllocID: "a1"}},
			}, {
				NodeID: "n6", NodeName: "node-six", NodePool: "default", Datacenter: "dc1",
				ScoreChange: -0.25,
			}, {
				NodeID: "n7", NodeName: "node-seven", NodePool: "default", Datacenter: "dc1",
				ScoreChange: -1e-10, // the rest of a sum of floats
			}},
			DatacenterChanges: []*api.RebalancerDatacenterChange{{
				AllocID: "aaaaaaaa-1111", Namespace: "default", JobID: "web", Datacenter: "dc1",
				ReplacementAllocID: "bbbbbbbb-2222", ReplacementDatacenter: "dc2",
			}},
			SkipsDropped: 3,
			Drains: []*api.RebalancerDrain{{
				NodeID: "n2", StartedAt: now, RequestedBy: "alice",
				Meta: map[string]string{"norca.rebalance.reason": "manual"},
			}},
			Cooldowns: []*api.RebalancerCooldown{{
				NodeID: "n3", NodeName: "node-three", Until: now.Add(time.Hour), DrainBy: "alice", BackedOff: true,
			}},
		},
	}
	for i := 0; i < 25; i++ {
		st.LastPass.Skips = append(st.LastPass.Skips, &api.RebalancerSkip{
			NodePool: "default", Datacenter: "dc1", NodeID: fmt.Sprintf("id%02d", i), Kind: "k", Reason: "r",
		})
	}

	out := formatRebalancerStatus(st, false, now)
	must.RegexMatch(t, regexp.MustCompile(`(?m)^Max Score Loss\s+= 0\.5$`), out)
	must.RegexMatch(t, regexp.MustCompile(`(?m)^Node\s+Pool\s+Datacenter\s+Fragmentation\s+Improvement\s+Utilization\s+Score\s+Allocations$`), out)
	must.RegexMatch(t, regexp.MustCompile(`(?m)^node-one\s.*\s0\.350\s+0\.200\s+\+0\.00\s+1$`), out)
	must.RegexMatch(t, regexp.MustCompile(`(?m)^node-six\s.*\s-0\.25\s+0$`), out)
	must.RegexMatch(t, regexp.MustCompile(`(?m)^node-seven\s.*\s\+0\.00\s+0$`), out)
	must.StrContains(t, out, "Moved To Another Datacenter")
	must.RegexMatch(t, regexp.MustCompile(`(?m)^Allocation\s+Job\s+From\s+To\s+Replacement$`), out)
	must.RegexMatch(t, regexp.MustCompile(`(?m)^aaaaaaaa\s+default/web\s+dc1\s+dc2\s+bbbbbbbb$`), out)
	must.StrContains(t, out, "0.700 -> 0.565")
	must.StrContains(t, out, "node-one")
	must.StrContains(t, out, "alice")
	must.StrContains(t, out, "(30s ago), took 12ms")
	must.StrContains(t, out, "Backed Off")
	must.StrContains(t, out, "yes")
	must.StrContains(t, out, "Last Error")
	must.StrContains(t, out, "boom")
	must.StrContains(t, out, "5 more skips; -verbose shows all")
	must.StrContains(t, out, "3 skips not kept by the server")
	must.StrContains(t, out, "id19")
	must.StrNotContains(t, out, "id20")

	out = formatRebalancerStatus(st, true, now)
	must.StrNotContains(t, out, "more skips")
	must.StrContains(t, out, "id24")
	must.RegexMatch(t, regexp.MustCompile(`(?m)^aaaaaaaa-1111\s+default/web\s+dc1\s+dc2\s+bbbbbbbb-2222$`), out)

	// A drain without a requester is a drain of the loop; a cooldown
	// without an identity shows "-", as node status does.
	st.LastPass.Drains = append(st.LastPass.Drains, &api.RebalancerDrain{NodeID: "n4", NodeName: "node-four", StartedAt: now})
	st.LastPass.Cooldowns = append(st.LastPass.Cooldowns, &api.RebalancerCooldown{
		NodeID: "n5", NodeName: "node-five", Until: now.Add(time.Hour),
	})
	out = formatRebalancerStatus(st, false, now)
	must.RegexMatch(t, regexp.MustCompile(`(?m)^node-four\s+\S+\s+rebalancer\s+<none>\s*$`), out)
	must.RegexMatch(t, regexp.MustCompile(`(?m)^node-five\s+\S+\s+-\s+no\s*$`), out)

	// A loop error before any pass.
	out = formatRebalancerStatus(&api.RebalancerStatus{
		Mode:     api.RebalancerModeOff,
		LastPass: &api.RebalancerPass{Error: "early"},
	}, false, now)
	must.StrContains(t, out, "No pass yet")
	must.StrContains(t, out, "early")
	must.StrContains(t, out, "None")

	// No pass at all: every section of it is empty.
	out = formatRebalancerStatus(&api.RebalancerStatus{Mode: api.RebalancerModeOff}, false, now)
	must.StrContains(t, out, "No pass yet")
	must.StrContains(t, out, "Moved To Another Datacenter[reset]\nNone")
}

// TestFormatRebalancerStatus_BlockedWork checks the whole output with the trigger
// "blocked", and that the section is there with this trigger only.
func TestFormatRebalancerStatus_BlockedWork(t *testing.T) {
	ci.Parallel(t)

	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	st := &api.RebalancerStatus{
		Server: "srv1", Mode: api.RebalancerModeActive,
		Config: api.RebalancerSettings{
			Interval: 5 * time.Minute, MaxConcurrentDrains: 1, Scope: "datacenter", Trigger: "blocked", MaxScoreLoss: 0.5,
		},
		LastPass: &api.RebalancerPass{
			Time: now.Add(-30 * time.Second), Duration: 12 * time.Millisecond,
			BlockedWork: []*api.RebalancerBlockedWork{
				{
					Namespace: "default", JobID: "web", Group: "api", JobVersion: 3, Priority: 90, Since: now.Add(-time.Hour),
					State: api.RebalancerWorkPlanned, NodeID: "n1", NodeName: "node-one", Reason: "the drain was started",
				},
				{
					Namespace: "default", JobID: "db", Group: "main", Priority: 70, Since: now.Add(-2 * time.Hour),
					State: api.RebalancerWorkHeld, NodeID: "n2", HeldUntil: now.Add(4 * time.Hour), Reason: "the node was drained for it",
				},
				{
					Namespace: "team", JobID: "batch", Group: "work", Priority: 50, Since: now.Add(-time.Minute),
					State: api.RebalancerWorkNoFit, Reason: "4 nodes checked, memory (4)",
				},
			},
			BlockedWorkDropped: 7, BlockedWorkChecked: true,
		},
	}
	want := `[bold]Rebalancer[reset]
Mode                  = active
Server                = srv1
Trigger               = blocked
Scope                 = datacenter
Interval              = 5m0s
Max Concurrent Drains = 1
Max Score Loss        = 0.5
Last Pass             = 2026-12-22T09:59:30Z (30s ago), took 12ms

[bold]Fragmentation[reset]
None

[bold]Blocked work[reset]
Job          Group  Version  Priority  Since                 State    Node      Held Until            Reason
default/web  api    3        90        2026-12-22T09:00:00Z  planned  node-one  -                     the drain was started
default/db   main   0        70        2026-12-22T08:00:00Z  held     n2        2026-12-22T14:00:00Z  the node was drained for it
team/batch   work   0        50        2026-12-22T09:59:00Z  no_fit   -         -                     4 nodes checked, memory (4)
7 works not kept by the server

[bold]Plans[reset]
None

[bold]Rebalance Drains[reset]
None

[bold]Cooldowns[reset]
None

[bold]Moved To Another Datacenter[reset]
None

[bold]Skips[reset]
None`
	must.Eq(t, want, formatRebalancerStatus(st, false, now))

	// The first 20 without -verbose.
	st.LastPass.BlockedWork, st.LastPass.BlockedWorkDropped = nil, 0
	for i := range 25 {
		st.LastPass.BlockedWork = append(st.LastPass.BlockedWork, &api.RebalancerBlockedWork{
			Namespace: "default", JobID: fmt.Sprintf("job%02d", i), Group: "g", State: api.RebalancerWorkNotChecked, Reason: "r",
		})
	}
	out := formatRebalancerStatus(st, false, now)
	must.StrContains(t, out, "job19")
	must.StrNotContains(t, out, "job20")
	must.StrContains(t, out, "\n5 more works; -verbose shows all\n")
	out = formatRebalancerStatus(st, true, now)
	must.StrContains(t, out, "job24")
	must.StrNotContains(t, out, "more works")

	// None waits.
	st.LastPass.BlockedWork = nil
	must.StrContains(t, formatRebalancerStatus(st, false, now), "[bold]Blocked work[reset]\nNone\n")

	// The pass did not look: disabled, or it failed before.
	st.LastPass.BlockedWorkChecked = false
	must.StrContains(t, formatRebalancerStatus(st, false, now), "[bold]Blocked work[reset]\nNot looked at in this pass\n")

	st.Config.Trigger = "fragmentation"
	out = formatRebalancerStatus(st, false, now)
	must.RegexMatch(t, regexp.MustCompile(`(?m)^Trigger\s+= fragmentation$`), out)
	must.StrNotContains(t, out, "Blocked work")
}
