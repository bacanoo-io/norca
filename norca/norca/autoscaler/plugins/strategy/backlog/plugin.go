// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package backlog is the backlog strategy: a backlog shared by the whole
// group, divided by what one instance carries.
package backlog

import (
	"fmt"
	"math"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/plugins"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	hclog "github.com/hashicorp/go-hclog"
)

const (
	pluginName = "backlog"

	// The keys read from the strategy block of a check.
	keyTarget       = "target"
	keyThreshold    = "threshold"
	keyMaxScaleUp   = "max_scale_up"
	keyMaxScaleDown = "max_scale_down"

	// defaultThreshold is the share by which the load of the instances has to
	// fall below what they carry before the count is lowered.
	defaultThreshold = 0.1
)

var pluginInfo = &plugins.PluginInfo{Name: pluginName, PluginType: sdk.PluginTypeStrategy}

// StrategyPlugin is the backlog implementation of plugins.Strategy.
type StrategyPlugin struct {
	logger hclog.Logger
}

var _ plugins.Strategy = (*StrategyPlugin)(nil)

// NewBacklogPlugin returns the backlog strategy.
func NewBacklogPlugin(log hclog.Logger) plugins.Strategy {
	return &StrategyPlugin{logger: log}
}

// SetConfig satisfies plugins.Base. The options are read from the check.
func (s *StrategyPlugin) SetConfig(_ map[string]string) error { return nil }

// PluginInfo satisfies plugins.Base.
func (s *StrategyPlugin) PluginInfo() (*plugins.PluginInfo, error) {
	return pluginInfo, nil
}

// Run takes the latest value as a backlog that the instances share, and asks
// for the instances that carry it: ceil(backlog / target). It scales up when
// that is above count. It scales down when it is below count and the load of
// the count that is there, backlog / (count x target), is below 1 - threshold;
// with no instance there is nothing to scale down. A backlog that is negative
// or not a finite number is no backlog and an error.
func (s *StrategyPlugin) Run(eval *sdk.ScalingCheckEvaluation, count int64) (*sdk.ScalingCheckEvaluation, error) {
	if len(eval.Metrics) == 0 {
		return nil, nil
	}
	cfg, err := parseConfig(eval.Check.Strategy.Config)
	if err != nil {
		return nil, err
	}

	value := eval.Metrics[len(eval.Metrics)-1].Value
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return nil, fmt.Errorf("the backlog %v is not a number of 0 or more", value)
	}

	want := sdk.CountFromFloat(math.Ceil(value / cfg.target))

	switch {
	case want > count:
		eval.Action.Direction = sdk.ScaleDirectionUp
		if cfg.maxScaleUp > 0 {
			want = min(want, sdk.AddCount(count, cfg.maxScaleUp))
		}
	case want < count && value/(float64(count)*cfg.target) < 1-cfg.threshold:
		eval.Action.Direction = sdk.ScaleDirectionDown
		if cfg.maxScaleDown > 0 {
			want = max(want, sdk.SubCount(count, cfg.maxScaleDown))
		}
	default:
		eval.Action.Direction = sdk.ScaleDirectionNone
		return eval, nil
	}

	s.logger.Trace("calculated scaling strategy results",
		"check_name", eval.Check.Name, "current_count", count, "new_count", want,
		"backlog", value, "target", cfg.target, "direction", eval.Action.Direction)

	eval.Action.Count = want
	eval.Action.Reason = fmt.Sprintf("scaling %s because the backlog is %v", eval.Action.Direction, value)
	return eval, nil
}
