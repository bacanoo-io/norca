// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package config

import (
	"reflect"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
)

func TestAutopilotConfig_Merge(t *testing.T) {
	ci.Parallel(t)

	trueValue, falseValue := true, false

	c1 := &AutopilotConfig{
		CleanupDeadServers:      &falseValue,
		ServerStabilizationTime: pointer.Of(1 * time.Second),
		LastContactThreshold:    pointer.Of(1 * time.Second),
		MaxTrailingLogs:         pointer.Of(1),
		MinQuorum:               pointer.Of(1),
		EnableRedundancyZones:   &trueValue,
		DisableUpgradeMigration: &falseValue,
		EnableCustomUpgrades:    &trueValue,
	}

	c2 := &AutopilotConfig{
		CleanupDeadServers:      &trueValue,
		ServerStabilizationTime: pointer.Of(2 * time.Second),
		LastContactThreshold:    pointer.Of(2 * time.Second),
		MaxTrailingLogs:         pointer.Of(2),
		MinQuorum:               pointer.Of(2),
		EnableRedundancyZones:   nil,
		DisableUpgradeMigration: nil,
		EnableCustomUpgrades:    nil,
	}

	e := &AutopilotConfig{
		CleanupDeadServers:      &trueValue,
		ServerStabilizationTime: pointer.Of(2 * time.Second),
		LastContactThreshold:    pointer.Of(2 * time.Second),
		MaxTrailingLogs:         pointer.Of(2),
		MinQuorum:               pointer.Of(2),
		EnableRedundancyZones:   &trueValue,
		DisableUpgradeMigration: &falseValue,
		EnableCustomUpgrades:    &trueValue,
	}

	result := c1.Merge(c2)
	if !reflect.DeepEqual(result, e) {
		t.Fatalf("bad:\n%#v\n%#v", result, e)
	}
}
