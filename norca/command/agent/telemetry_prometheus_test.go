// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	prom "github.com/prometheus/client_golang/prometheus"
)

// counterValue gathers reg and returns the value of the counter, or -1 when
// the registry does not have it.
func counterValue(t *testing.T, reg *prom.Registry, name string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == name && len(f.GetMetric()) > 0 {
			return f.GetMetric()[0].GetCounter().GetValue()
		}
	}
	return -1
}

// TestNewPrometheusSink_PrunesWithoutScrape counts once, lets the counter go
// stale while nothing scrapes, and counts again. A sink that dropped the
// stale counter starts it again at 1; a sink that kept it shows 2.
func TestNewPrometheusSink_PrunesWithoutScrape(t *testing.T) {
	const name = "norca_test_stale_total"
	key := []string{"norca", "test", "stale_total"}

	cases := []struct {
		name       string
		expiration time.Duration
		idle       time.Duration
		want       float64
	}{
		{name: "stale counter dropped without a scrape", expiration: time.Minute, idle: 5 * time.Minute, want: 1},
		{name: "counter updated within the expiration is kept", expiration: time.Minute, idle: 30 * time.Second, want: 2},
		{name: "expiration 0 keeps every metric", expiration: 0, idle: time.Hour, want: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				reg := prom.NewRegistry()
				sink, err := newPrometheusSink(ctx, tc.expiration, reg)
				if err != nil {
					t.Fatal(err)
				}

				sink.IncrCounter(key, 1)
				// nothing scrapes the endpoint
				time.Sleep(tc.idle)
				synctest.Wait()
				sink.IncrCounter(key, 1)

				if got := counterValue(t, reg, name); got != tc.want {
					t.Fatalf("counter after %v without a scrape = %v, want %v", tc.idle, got, tc.want)
				}
				cancel()
				synctest.Wait()
			})
		})
	}
}
