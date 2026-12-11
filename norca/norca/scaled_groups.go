// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-memdb"
	metrics "github.com/hashicorp/go-metrics"
)

// scaledGroupsRetry is the wait after a failed read of the scaling policies.
const scaledGroupsRetry = 5 * time.Second

// scaledSet is what the scaling policies scale, as the servers keep it. It
// is a struct so that the targets that are not task groups can join the
// task groups later.
type scaledSet struct {
	// groups are the task groups a policy scales (autoscaler.ScaledGroupKeys).
	groups map[metricsstore.GroupKey]struct{}
}

// isScaledGroup reports whether a scaling policy scales the task group. It
// does not depend on the metrics store.
func (s *Server) isScaledGroup(k metricsstore.GroupKey) bool {
	set := s.scaledGroups.Load()
	if set == nil {
		return false
	}
	_, ok := set.groups[k]
	return ok
}

// scaledGroupsLoop keeps the set of the scaled task groups current: it
// rebuilds the set from the scaling policies, of every engine, whenever the
// scaling policy table changes, and gives it to the metrics store when there
// is one. It runs on every server and blocks until ctx is canceled.
func (s *Server) scaledGroupsLoop(ctx context.Context) {
	for {
		// The state store is replaced when a snapshot is restored and the
		// old one is abandoned: take it again on every round.
		store := s.fsm.State()
		ws := memdb.NewWatchSet()
		ws.Add(store.AbandonCh())

		groups, err := scaledGroupsOf(ws, store, s.nomadAPMNames())
		if err != nil {
			s.logger.Error("failed to read the scaling policies for the scaled groups", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(scaledGroupsRetry):
				continue
			}
		}
		s.scaledGroups.Store(&scaledSet{groups: groups})
		if s.metricsStore != nil {
			s.metricsStore.SetScaledGroups(groups)
		}

		if err := ws.WatchCtx(ctx); err != nil {
			return
		}
	}
}

// nomadAPMNames returns the names of the APMs backed by the nomad-apm driver
// in the autoscaler configuration. Where the server has no autoscaler, only
// the built-in name is known.
func (s *Server) nomadAPMNames() []string {
	if s.autoscaler != nil {
		if cfg := s.autoscaler.Config(); cfg != nil {
			return cfg.NomadAPMNames()
		}
	}
	return []string{plugins.InternalAPMNomad}
}

// scaledGroupsOf reads the scaled task groups of the scaling policies of
// store, adding what it read to ws.
func scaledGroupsOf(ws memdb.WatchSet, store *state.StateStore, nomadAPMs []string) (map[metricsstore.GroupKey]struct{}, error) {
	iter, err := store.ScalingPolicies(ws)
	if err != nil {
		return nil, err
	}
	groups := map[metricsstore.GroupKey]struct{}{}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		for _, k := range autoscaler.ScaledGroupKeys(raw.(*structs.ScalingPolicy), nomadAPMs) {
			groups[k] = struct{}{}
		}
	}
	return groups, nil
}

// keepScaledAppMetrics leaves the application values of a usage report only
// in the groups a scaling policy scales, and in them only the names the
// current version of the job declares in its metrics block, as the state of
// this server has it. The values dropped are counted
// (norca.server.bus.telemetry.unscaled_values for an unscaled group,
// norca.server.bus.telemetry.undeclared_app_metrics for a name that is not
// declared or not valid). The usage values of every group pass unchanged,
// also those of a group that is left without application values.
func (s *Server) keepScaledAppMetrics(report *structs.TaskGroupUsageReport) {
	var unscaled, undeclared int
	type jobKey struct{ namespace, job string }
	jobs := map[jobKey]*structs.Job{}
	for _, g := range report.Groups {
		if g == nil || len(g.App) == 0 {
			continue
		}
		key := metricsstore.GroupKey{Namespace: g.Namespace, Job: g.JobID, Group: g.TaskGroup}
		if !s.isScaledGroup(key) {
			unscaled += len(g.App)
			g.App = nil
			continue
		}
		jk := jobKey{g.Namespace, g.JobID}
		job, seen := jobs[jk]
		if !seen {
			job = s.currentJob(g)
			jobs[jk] = job
		}
		var declared *structs.TaskGroupMetrics
		if job != nil {
			if tg := job.LookupTaskGroup(g.TaskGroup); tg != nil {
				declared = tg.Metrics
			}
		}
		for name := range g.App {
			if !structs.ValidAppMetricName(name) || !declared.Includes(name) {
				delete(g.App, name)
				undeclared++
			}
		}
		if len(g.App) == 0 {
			g.App = nil
		}
	}
	if unscaled > 0 {
		metrics.IncrCounter([]string{"server", "bus", "telemetry", "unscaled_values"}, float32(unscaled))
	}
	if undeclared > 0 {
		metrics.IncrCounter([]string{"server", "bus", "telemetry", "undeclared_app_metrics"}, float32(undeclared))
	}
}

// currentJob returns the current version of the job of the group; nil when
// the state has none or cannot be read.
func (s *Server) currentJob(g *structs.TaskGroupUsage) *structs.Job {
	job, err := s.fsm.State().JobByID(nil, g.Namespace, g.JobID)
	if err != nil {
		s.logger.Debug("system bus: reading the job of a usage report failed; its application values are dropped",
			"namespace", g.Namespace, "job_id", g.JobID, "error", err)
		return nil
	}
	return job
}
