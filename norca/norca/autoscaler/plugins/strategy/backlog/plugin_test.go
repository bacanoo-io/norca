// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backlog

import (
	"math"
	"testing"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	hclog "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

func evalOf(value float64, config map[string]string) *sdk.ScalingCheckEvaluation {
	return &sdk.ScalingCheckEvaluation{
		Metrics: sdk.TimestampedMetrics{{Value: value}},
		Check:   &sdk.ScalingPolicyCheck{Strategy: &sdk.ScalingPolicyStrategy{Config: config}},
		Action:  &sdk.ScalingAction{},
	}
}

func TestBacklog_Run(t *testing.T) {
	tests := []struct {
		name      string
		value     float64
		count     int64
		config    map[string]string
		direction sdk.ScaleDirection
		want      int64
	}{
		{"a shared backlog of 1240, one worker carries 100, from zero", 1240, 0, nil, sdk.ScaleDirectionUp, 13},
		{"the 13 workers that carry 1240 stay", 1240, 13, nil, sdk.ScaleDirectionNone, 0},
		{"a backlog of 1000 needs 10 workers whatever 2 are asked for", 1000, 2, nil, sdk.ScaleDirectionUp, 10},
		{"a load of 0.9 of what the workers carry is not below the band", 900, 10, nil, sdk.ScaleDirectionNone, 0},
		{"a load of 0.89 of what the workers carry is below the band", 890, 10, nil, sdk.ScaleDirectionDown, 9},
		{"an empty backlog scales to zero", 0, 5, nil, sdk.ScaleDirectionDown, 0},
		{"an empty backlog on no workers does nothing", 0, 0, nil, sdk.ScaleDirectionNone, 0},
		{"the scale up is capped", 1240, 0, map[string]string{"max_scale_up": "5"}, sdk.ScaleDirectionUp, 5},
		{"the scale down is capped", 0, 5, map[string]string{"max_scale_down": "2"}, sdk.ScaleDirectionDown, 3},
		{"a wider band holds a small drop", 800, 10, map[string]string{"threshold": "0.3"}, sdk.ScaleDirectionNone, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := map[string]string{"target": "100"}
			for k, v := range tt.config {
				config[k] = v
			}
			s := NewBacklogPlugin(hclog.NewNullLogger())
			got, err := s.Run(evalOf(tt.value, config), tt.count)
			must.NoError(t, err)
			must.NotNil(t, got)
			must.Eq(t, tt.direction, got.Action.Direction)
			if tt.direction != sdk.ScaleDirectionNone {
				must.Eq(t, tt.want, got.Action.Count)
			}
		})
	}
}

func TestBacklog_RunRefusesWhatIsNotABacklog(t *testing.T) {
	for name, value := range map[string]float64{
		"negative": -1, "not a number": math.NaN(), "infinite": math.Inf(1),
	} {
		t.Run(name, func(t *testing.T) {
			s := NewBacklogPlugin(hclog.NewNullLogger())
			got, err := s.Run(evalOf(value, map[string]string{"target": "100"}), 3)
			must.Error(t, err)
			must.Nil(t, got)
		})
	}
}

func TestBacklog_RunNoMetrics(t *testing.T) {
	s := NewBacklogPlugin(hclog.NewNullLogger())
	eval := evalOf(1, map[string]string{"target": "100"})
	eval.Metrics = nil
	got, err := s.Run(eval, 3)
	must.NoError(t, err)
	must.Nil(t, got)
}

func TestBacklog_ValidateConfig(t *testing.T) {
	must.NoError(t, ValidateConfig(map[string]string{"target": "100"}))
	must.NoError(t, ValidateConfig(map[string]string{
		"target": "0.5", "threshold": "0", "max_scale_up": "3", "max_scale_down": "1"}))

	bad := map[string]map[string]string{
		"no target":          {},
		"target 0":           {"target": "0"},
		"target -1":          {"target": "-1"},
		"target nan":         {"target": "NaN"},
		"target inf":         {"target": "Inf"},
		"target text":        {"target": "many"},
		"threshold 1":        {"target": "1", "threshold": "1"},
		"threshold -0.1":     {"target": "1", "threshold": "-0.1"},
		"threshold text":     {"target": "1", "threshold": "x"},
		"max_scale_up 0":     {"target": "1", "max_scale_up": "0"},
		"max_scale_up -1":    {"target": "1", "max_scale_up": "-1"},
		"max_scale_up 1.5":   {"target": "1", "max_scale_up": "1.5"},
		"max_scale_down 0":   {"target": "1", "max_scale_down": "0"},
		"max_scale_down txt": {"target": "1", "max_scale_down": "x"},
	}
	for name, config := range bad {
		t.Run(name, func(t *testing.T) {
			must.Error(t, ValidateConfig(config))
		})
	}
}
