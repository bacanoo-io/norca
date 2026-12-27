// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"math"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-memdb"
	metrics "github.com/hashicorp/go-metrics"
)

// EventPublisher publishes the events of the Scaling topic.
type EventPublisher func(eventType string, ev *structs.ScalingDecisionEvent)

// capAtQuota caps a scale up at the quota ceiling of the job's namespace:
// the instances of the group that count in the quota already, up to the
// desired count, plus the number of allocations of the group's size that still
// fit into the quota. It returns false if the group can't grow at all. Both
// cases publish a ScalingQuotaCapped event, but not one at each evaluation
// (tellsQuotaCap).
func (r *runner) capAtQuota(store *state.StateStore, c *compiledPolicy, t *targetState,
	action *sdk.ScalingAction, check string, now time.Time) (bool, error) {

	remaining, err := store.QuotaRemainingForNamespace(nil, c.key.namespace)
	if err != nil {
		return false, err
	}
	if remaining == nil {
		return true, nil
	}
	// An allocation is counted with its memory_max only when the scheduler
	// gives it one.
	_, schedConfig, err := store.SchedulerConfig()
	if err != nil {
		return false, err
	}
	var pool *structs.NodePool
	if t.job != nil {
		if pool, err = store.NodePoolByName(nil, t.job.NodePool); err != nil {
			return false, err
		}
	}
	oversub := structs.MemoryOversubscriptionEnabled(schedConfig, pool)

	// Reserved cores count against the CPU limit with the MHz of the node
	// the allocation lands on, which is not known here. The ceiling takes
	// the fastest core of the ready nodes of the job's node pool: it may
	// allow fewer allocations than fit on slower nodes, never more than
	// the scheduler will place.
	var perCore int64
	if structs.TaskGroupUsesCores(t.group) {
		poolName := ""
		if t.job != nil {
			poolName = t.job.NodePool
		}
		if perCore, err = maxSharesPerCore(store, poolName); err != nil {
			return false, err
		}
	}
	fit := remaining.MaxAllocs(structs.TaskGroupQuotaResources(t.group, perCore).WithMemoryOversubscription(oversub))
	existing := t.existing()
	if fit < 0 || fit > math.MaxInt64-existing {
		// No limit, or one that no count reaches.
		return true, nil
	}

	ceiling := existing + fit
	if action.Count <= ceiling {
		return true, nil
	}

	metrics.IncrCounter([]string{"autoscaler", "scale", "quota_capped"}, 1)
	if r.exec.tellsQuotaCap(c.key, remaining.Quota, ceiling, now) {
		r.tellQuotaCap(c, t, action, check, remaining.Quota, ceiling, now)
	}

	if ceiling <= t.desired || ceiling < c.policy.Min {
		return false, nil
	}
	action.Reason = fmt.Sprintf("%s (capped from %d to %d by quota %q)",
		action.Reason, action.Count, ceiling, remaining.Quota)
	action.Count = ceiling
	return true, nil
}

// quotaCap is the ceiling of a target that was told last.
type quotaCap struct {
	quota   string
	ceiling int64
	at      time.Time
}

// quotaCapInterval is how often a ceiling that stays the same is told again: a
// load that asks for more than the quota has can last for days, and the buffer
// of the events is one for all topics.
const quotaCapInterval = time.Hour

// tellsQuotaCap reports whether the ceiling of a target is to be told: it is
// another one than the last, or the last time is quotaCapInterval ago.
func (e *executor) tellsQuotaCap(key targetKey, quota string, ceiling int64, now time.Time) bool {
	e.l.Lock()
	defer e.l.Unlock()
	last, ok := e.quotaCaps[key]
	if ok && last.quota == quota && last.ceiling == ceiling && now.Sub(last.at) < quotaCapInterval {
		return false
	}
	e.quotaCaps[key] = quotaCap{quota: quota, ceiling: ceiling, at: now}
	return true
}

// tellQuotaCap logs and publishes that a scale up is capped at the ceiling of a
// quota.
func (r *runner) tellQuotaCap(c *compiledPolicy, t *targetState, action *sdk.ScalingAction, check, quota string,
	ceiling int64, now time.Time) {

	r.logger.Info("scale up capped by the namespace quota", "policy_id", c.policy.ID,
		"target", c.key.String(), "quota", quota, "desired", action.Count, "ceiling", ceiling)

	r.exec.publish(structs.TypeScalingQuotaCapped, &structs.ScalingDecisionEvent{
		Namespace:     c.key.namespace,
		JobID:         c.key.job,
		Group:         c.key.group,
		PolicyID:      c.policy.ID,
		PreviousCount: t.desired,
		Count:         max(ceiling, t.desired), // a group is not lowered for the quota
		DesiredCount:  action.Count,
		Direction:     sdk.ScaleDirection(sdk.ScaleDirectionUp).String(),
		Check:         check,
		Reason:        action.Reason,
		Quota:         quota,
		Time:          now.UnixNano(),
	})
}

// publish publishes an event of the Scaling topic, if a publisher is set.
func (e *executor) publish(eventType string, ev *structs.ScalingDecisionEvent) {
	if e.events != nil {
		e.events(eventType, ev)
	}
}

// maxSharesPerCore returns the MHz of the fastest core of the ready nodes of
// the node pool (of all node pools for "" or the pool "all"), or zero if
// there is none.
func maxSharesPerCore(store *state.StateStore, pool string) (int64, error) {
	var iter memdb.ResultIterator
	var err error
	if pool == "" || pool == structs.NodePoolAll {
		iter, err = store.Nodes(nil)
	} else {
		iter, err = store.NodesByNodePool(nil, pool)
	}
	if err != nil {
		return 0, err
	}
	var highest int64
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		node := raw.(*structs.Node)
		if !node.Ready() || node.NodeResources == nil || node.NodeResources.Cpu.TotalCpuCores == 0 {
			continue
		}
		highest = max(highest, node.NodeResources.Cpu.SharesPerCore())
	}
	return highest, nil
}
