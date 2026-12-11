// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
)

// MetricsAPI is the part of the metrics API the SDK uses.
type MetricsAPI interface {
	// ReportMetrics reports the values of r, which the scaling policies of
	// its target can read (the "report" source). A report the servers
	// throttle (a target is reported once per second, and a caller has a
	// budget) returns an error wrapping ErrThrottled; a token without the
	// "submit-metrics" capability gets a 403 error.
	ReportMetrics(ctx context.Context, r *api.MetricsReport) error
}

// MetricsTarget names the task group the reported values belong to.
type MetricsTarget struct {
	Namespace string
	Job       string
	Group     string
}

// ReportOption changes how a report is sent.
type ReportOption func(*api.MetricsReport)

// WithTTL sets how long the reported values stay current. Without it the
// scaling policy that reads them decides.
func WithTTL(ttl time.Duration) ReportOption {
	return func(r *api.MetricsReport) { r.TTL = ttl }
}

// ReportMetrics reports values measured for a task group, for its scaling
// policies to read. The controller needs a token with the "submit-metrics"
// capability in the namespace of the target (or "write"). It returns an
// error wrapping ErrThrottled when the servers throttle it: a target may be
// reported once per second, so a controller that reports on every reconcile
// should expect it and report again on its next pass.
func (c *Controller) ReportMetrics(ctx context.Context, target MetricsTarget, values map[string]float64, opts ...ReportOption) error {
	r := &api.MetricsReport{
		Namespace: target.Namespace,
		Target:    api.MetricsTarget{Job: target.Job, Group: target.Group},
		Values:    values,
	}
	for _, opt := range opts {
		opt(r)
	}
	return c.backend.ReportMetrics(ctx, r)
}

func (b *apiBackend) ReportMetrics(ctx context.Context, r *api.MetricsReport) error {
	w := (&api.WriteOptions{Namespace: r.Namespace}).WithContext(ctx)
	_, err := b.client.Metrics().Report(r, w)
	if IsThrottled(err) {
		return fmt.Errorf("metrics %s/%s/%s: %w: %w", r.Namespace, r.Target.Job, r.Target.Group, ErrThrottled, err)
	}
	return err
}
