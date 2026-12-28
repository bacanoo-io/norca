// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stats

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
)

func TestCpuStatsPercent(t *testing.T) {
	ci.Parallel(t)

	cs := NewCpuStats()
	cs.Percent(79.7)
	time.Sleep(1 * time.Second)
	percent := cs.Percent(80.69)
	expectedPercent := 98.00
	if percent < expectedPercent && percent > (expectedPercent+1.00) {
		t.Fatalf("expected: %v, actual: %v", expectedPercent, percent)
	}
}

// The CPU fingerprint of the client sets the total while the collectors of the
// usage read it.
func TestCpuTotalTicks_Concurrent(t *testing.T) {
	before := CpuTotalTicks()
	defer SetCpuTotalTicks(before)

	done := make(chan struct{})
	go func() {
		defer close(done)
		SetCpuTotalTicks(2000)
	}()
	_ = CpuTotalTicks()
	<-done
	if got := CpuTotalTicks(); got != 2000 {
		t.Fatalf("expected 2000, got %d", got)
	}
}
