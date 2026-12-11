// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"maps"
	"slices"
)

// ScalingSample is the state of a scaled target at the last evaluation of its
// policy: what the metrics store keeps as the scaling series.
type ScalingSample struct {
	PolicyID  string
	Namespace string
	Job       string
	Group     string

	// Kind ("group/Kind") and Name are those of the custom object the policy
	// scales; empty for a task group.
	Kind string
	Name string

	// TargetRead is false for an evaluation that ended before the target was
	// read: Desired, Running and Observed are unknown then.
	TargetRead bool
	Desired    int64
	Running    int64

	// Observed is nil while it is not known.
	Observed *float64

	// HoldReason is why the evaluation was held; empty when it was not.
	HoldReason string

	// HeldReasons are the reasons the policy was held for at any evaluation
	// since the previous call of ScalingSamples, sorted. A hold shorter than
	// the interval between two samples shows only here.
	HeldReasons []string
}

// ScalingSamples returns the last evaluation of every policy that has one, by
// policy ID. It is empty while the autoscaler does not run on this server.
func (a *Autoscaler) ScalingSamples() []ScalingSample {
	r := a.runner.Load()
	if r == nil {
		return nil
	}
	return r.status.samples()
}

// samples is ScalingSamples of the book.
func (b *statusBook) samples() []ScalingSample {
	b.l.Lock()
	defer b.l.Unlock()
	out := make([]ScalingSample, 0, len(b.last))
	for id, eval := range b.last {
		target := b.targets[id]
		s := ScalingSample{
			PolicyID:   id,
			Namespace:  target.key.namespace,
			Job:        target.key.job,
			Group:      target.key.group,
			Kind:       target.objectKind,
			Name:       target.objectName,
			TargetRead: eval.TargetRead,
			Desired:    eval.Desired,
			Running:    eval.Running,
			Observed:   copyFloat(eval.Observed),
		}
		if eval.Outcome == OutcomeHeld {
			s.HoldReason = eval.HoldReason
		}
		s.HeldReasons = slices.Sorted(maps.Keys(b.latched[id]))
		out = append(out, s)
	}
	// What was latched is handed out: the next sample starts again.
	clear(b.latched)
	slices.SortFunc(out, func(x, y ScalingSample) int {
		switch {
		case x.PolicyID < y.PolicyID:
			return -1
		case x.PolicyID > y.PolicyID:
			return 1
		}
		return 0
	})
	return out
}
