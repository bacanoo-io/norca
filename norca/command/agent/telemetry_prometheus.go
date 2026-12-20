// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"context"
	"time"

	promsink "github.com/hashicorp/go-metrics/prometheus"
	prom "github.com/prometheus/client_golang/prometheus"
)

// newPrometheusSink makes the metrics sink behind the Prometheus endpoint.
//
// The sink drops a metric that was not updated for the expiration
// (telemetry.prometheus.expiration) only when it is collected, that is when
// the endpoint is scraped. An agent that nothing scrapes kept every metric it
// ever made, such as those of allocations that are long gone. The sink's own
// pruning drops them without a scrape; it runs until ctx ends. An expiration
// of 0 keeps every metric, as before.
func newPrometheusSink(ctx context.Context, expiration time.Duration, reg prom.Registerer) (*promsink.PrometheusSink, error) {
	sink, err := promsink.NewPrometheusSinkFrom(promsink.PrometheusOpts{
		Expiration: expiration,
		Registerer: reg,
	})
	if err != nil {
		return nil, err
	}
	sink.RunBackgroundCleanup(ctx)
	return sink, nil
}
