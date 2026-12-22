// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"bytes"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"
)

func TestRebalancerStatus_MsgpackRoundTrip(t *testing.T) {
	ci.Parallel(t)

	at := time.Unix(1_800_000_000, 0).UTC()
	in := &RebalancerStatusResponse{
		Status: &RebalancerStatus{
			Server: "srv.global", Mode: RebalancerModeDryRun, Running: true,
			Config: RebalancerSettings{
				Enabled: true, DryRun: true, Interval: time.Minute, MaxConcurrentDrains: 2,
				DrainTimeout: time.Hour, FragmentationThreshold: 0.5, MinImprovement: 0.1,
				MaxCandidateUtilization: 0.4, MaxTargetUtilization: 0.85, MaxScoreLoss: 0.5, NodeCooldown: 6 * time.Hour,
				NodePools: []string{"default"}, MinPoolNodes: 3, CancelOnBlockedEvals: true,
				AfterDrain: "eligible", Scope: "datacenter", Trigger: "blocked",
			},
			LastPass: &RebalancerPass{
				Time: at, Duration: time.Second, Error: "e", Supervising: true, DryRun: true, Scope: "region",
				Fragmentation: []*RebalancerFragmentation{{NodePool: "p", Datacenter: "dc1", CPU: 0.1, Memory: 0.2, Max: 0.2}},
				Plans: []*RebalancerPlan{{
					NodeID: "n", NodeName: "nn", NodePool: "p", Datacenter: "dc1", Scope: "region",
					Before: RebalancerFrag{CPU: 0.1, Memory: 0.2, Max: 0.2}, After: RebalancerFrag{CPU: 0.1, Memory: 0.1, Max: 0.1},
					Improvement: 0.1, Utilization: 0.3, ScoreChange: -0.7, MaxScoreLoss: 1, BlockedWork: "ns/j/g@3",
					Moves: []*RebalancerPlannedMove{{
						AllocID: "a", TargetNodeID: "t", HintDatacenter: "dc2", Scored: true, ScoreBefore: 0.9, ScoreAfter: -0.1,
					}},
				}},
				Skips:        []*RebalancerSkip{{NodePool: "p", Datacenter: "dc1", NodeID: "n", NodeName: "nn", Kind: "cooldown", Reason: "r"}},
				SkipsDropped: 2,
				Drains: []*RebalancerDrain{{
					NodeID: "n", NodeName: "nn", StartedAt: at, RequestedBy: "acc",
					Meta: map[string]string{DrainMetaRebalanceRequestedBy: "acc"},
				}},
				Cooldowns: []*RebalancerCooldown{{
					NodeID: "n", NodeName: "nn", Until: at.Add(time.Hour), DrainBy: "rebalancer", BackedOff: true, CancelReason: "c",
				}},
				DatacenterChanges: []*RebalancerDatacenterChange{{
					AllocID: "a", Namespace: "ns", JobID: "j", Group: "g", NodeID: "n", NodeName: "nn", Datacenter: "dc1",
					ReplacementAllocID: "b", ReplacementNodeID: "m", ReplacementNodeName: "mn", ReplacementDatacenter: "dc2",
				}},
				BlockedWork: []*RebalancerBlockedWork{{
					Namespace: "ns", JobID: "j", Group: "g", JobVersion: 3, Priority: 70, Since: at,
					State: RebalancerWorkHeld, NodeID: "n", NodeName: "nn", HeldUntil: at.Add(time.Hour), Reason: "r",
				}},
				BlockedWorkDropped: 5, BlockedWorkChecked: true,
			},
		},
		QueryMeta: QueryMeta{Index: 7, KnownLeader: true},
	}

	var buf bytes.Buffer
	must.NoError(t, codec.NewEncoder(&buf, MsgpackHandle).Encode(in))
	out := &RebalancerStatusResponse{}
	must.NoError(t, codec.NewDecoder(&buf, MsgpackHandle).Decode(out))
	must.Eq(t, in, out)

	// Empty slices and maps survive too.
	empty := &RebalancerStatusResponse{Status: &RebalancerStatus{
		Config: RebalancerSettings{NodePools: []string{}},
		LastPass: &RebalancerPass{
			Fragmentation: []*RebalancerFragmentation{}, Plans: []*RebalancerPlan{}, Skips: []*RebalancerSkip{},
			Drains: []*RebalancerDrain{{Meta: map[string]string{}}}, Cooldowns: []*RebalancerCooldown{},
			DatacenterChanges: []*RebalancerDatacenterChange{}, BlockedWork: []*RebalancerBlockedWork{},
		},
	}}
	buf.Reset()
	must.NoError(t, codec.NewEncoder(&buf, MsgpackHandle).Encode(empty))
	got := &RebalancerStatusResponse{}
	must.NoError(t, codec.NewDecoder(&buf, MsgpackHandle).Decode(got))
	must.Eq(t, empty, got)
	must.NotNil(t, got.Status.LastPass.Plans)
	must.NotNil(t, got.Status.LastPass.DatacenterChanges)
	must.NotNil(t, got.Status.LastPass.BlockedWork)
	must.NotNil(t, got.Status.Config.NodePools)
}
