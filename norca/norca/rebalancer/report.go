// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"maps"
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Report returns the status of the rebalancer as the wire type: the live
// configuration, the mode, and the last pass (nil before the first). server
// is the name of the answering server. The result is a deep copy, and every
// slice and map in it is non-nil.
func (r *Rebalancer) Report(server string) *structs.RebalancerStatus {
	r.l.Lock()
	defer r.l.Unlock()

	running := r.cancel != nil
	out := &structs.RebalancerStatus{
		Server:  server,
		Mode:    reportMode(r.cfg, running),
		Running: running,
		Config:  reportSettings(r.cfg),
	}
	if r.status != nil {
		out.LastPass = reportPass(r.status)
	}
	return out
}

func reportMode(cfg *Config, running bool) string {
	switch {
	case !cfg.Enabled && running:
		return structs.RebalancerModeSupervising
	case !cfg.Enabled:
		return structs.RebalancerModeOff
	case cfg.DryRun:
		return structs.RebalancerModeDryRun
	}
	return structs.RebalancerModeActive
}

func reportSettings(c *Config) structs.RebalancerSettings {
	return structs.RebalancerSettings{
		Enabled:                 c.Enabled,
		DryRun:                  c.DryRun,
		Interval:                c.Interval,
		MaxConcurrentDrains:     c.MaxConcurrentDrains,
		DrainTimeout:            c.DrainTimeout,
		FragmentationThreshold:  c.FragmentationThreshold,
		MinImprovement:          c.MinImprovement,
		MaxCandidateUtilization: c.MaxCandidateUtilization,
		MaxTargetUtilization:    c.MaxTargetUtilization,
		MaxScoreLoss:            c.MaxScoreLoss,
		NodeCooldown:            c.NodeCooldown,
		NodePools:               append([]string{}, c.NodePools...),
		MinPoolNodes:            c.MinPoolNodes,
		CancelOnBlockedEvals:    c.CancelOnBlockedEvals,
		AfterDrain:              c.AfterDrain,
		Scope:                   c.Scope,
		Trigger:                 c.Trigger,
	}
}

func reportFrag(f Frag) structs.RebalancerFrag {
	return structs.RebalancerFrag{CPU: f.CPU, Memory: f.Memory, Max: f.Max()}
}

// reportPass converts a status into the wire pass. A status that holds only
// the error of the loop has a zero LastPass time, and so has the wire pass.
func reportPass(s *Status) *structs.RebalancerPass {
	p := &structs.RebalancerPass{
		Time:          s.LastPass,
		Duration:      s.LastPassDuration,
		Error:         s.LastError,
		Supervising:   s.Supervising,
		DryRun:        s.DryRun,
		Scope:         s.Scope,
		SkipsDropped:  s.SkipsDropped,
		Fragmentation: make([]*structs.RebalancerFragmentation, 0, len(s.Fragmentation)),
		Plans:         make([]*structs.RebalancerPlan, 0, len(s.Plans)),
		Skips:         make([]*structs.RebalancerSkip, 0, len(s.Skips)),
		Drains:        make([]*structs.RebalancerDrain, 0, len(s.Drains)),
		Cooldowns:     make([]*structs.RebalancerCooldown, 0, len(s.Cooldowns)),

		DatacenterChanges: make([]*structs.RebalancerDatacenterChange, 0, len(s.DatacenterChanges)),

		BlockedWork:        make([]*structs.RebalancerBlockedWork, 0, len(s.BlockedWork)),
		BlockedWorkDropped: s.BlockedWorkDropped,
		BlockedWorkChecked: s.BlockedWorkChecked,
	}
	for _, f := range s.Fragmentation {
		p.Fragmentation = append(p.Fragmentation, &structs.RebalancerFragmentation{
			NodePool: f.NodePool, Datacenter: f.Datacenter,
			CPU: f.CPU, Memory: f.Memory, Max: f.Max(),
		})
	}
	for _, pl := range s.Plans {
		if pl == nil {
			continue
		}
		p.Plans = append(p.Plans, reportPlan(pl))
	}
	for _, sk := range s.Skips {
		p.Skips = append(p.Skips, &structs.RebalancerSkip{
			NodePool: sk.NodePool, Datacenter: sk.Datacenter, NodeID: sk.NodeID,
			NodeName: sk.NodeName, Kind: string(sk.Kind), Reason: sk.Reason,
		})
	}
	for _, d := range s.Drains {
		meta := maps.Clone(d.Meta)
		if meta == nil {
			meta = map[string]string{}
		}
		p.Drains = append(p.Drains, &structs.RebalancerDrain{
			NodeID: d.NodeID, NodeName: d.NodeName, StartedAt: d.StartedAt,
			RequestedBy: meta[structs.DrainMetaRebalanceRequestedBy], Meta: meta,
		})
	}
	for _, c := range slices.Clone(s.Cooldowns) {
		p.Cooldowns = append(p.Cooldowns, &structs.RebalancerCooldown{
			NodeID: c.NodeID, NodeName: c.NodeName, Until: c.Until, DrainBy: c.DrainBy,
			BackedOff: c.BackedOff, CancelReason: c.CancelReason,
		})
	}
	for _, c := range s.DatacenterChanges {
		change := structs.RebalancerDatacenterChange(c)
		p.DatacenterChanges = append(p.DatacenterChanges, &change)
	}
	for _, w := range s.BlockedWork {
		work := structs.RebalancerBlockedWork(w)
		p.BlockedWork = append(p.BlockedWork, &work)
	}
	return p
}

// reportPlan converts a plan into the wire plan; Moves is non-nil.
func reportPlan(pl *Plan) *structs.RebalancerPlan {
	wp := &structs.RebalancerPlan{
		NodeID: pl.NodeID, NodeName: pl.NodeName, NodePool: pl.NodePool,
		Datacenter: pl.Datacenter, Scope: pl.Scope,
		Before: reportFrag(pl.Before), After: reportFrag(pl.After),
		Improvement: pl.Improvement, Utilization: pl.Utilization,
		ScoreChange: pl.ScoreChange, MaxScoreLoss: pl.MaxScoreLoss,
		Moves: make([]*structs.RebalancerPlannedMove, 0, len(pl.Moves)),
	}
	if pl.Work != nil {
		wp.BlockedWork = pl.Work.Key()
	}
	for _, m := range pl.Moves {
		wp.Moves = append(wp.Moves, &structs.RebalancerPlannedMove{
			AllocID: m.AllocID, TargetNodeID: m.TargetNodeID, HintDatacenter: pl.Hints[m.AllocID],
			Scored: m.Scored, ScoreBefore: m.ScoreBefore, ScoreAfter: m.ScoreAfter,
		})
	}
	return wp
}
