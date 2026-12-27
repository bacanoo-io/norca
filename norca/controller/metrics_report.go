// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
)

// MetricsAPI is the part of the metrics API the SDK uses.
type MetricsAPI interface {
	// ReportMetrics reports the values of r, which the checks of the scaling
	// policies of its target read as reported.<name> through the built-in
	// metrics (a check with no source). A report the servers
	// throttle (a target is reported once per second, and a caller has a
	// budget) returns an error wrapping ErrThrottled; a token without the
	// "submit-metrics" capability gets a 403 error.
	ReportMetrics(ctx context.Context, r *api.MetricsReport) error
}

// ObjectRef names a custom object: its kind and its name.
type ObjectRef struct {
	Kind Kind
	Name string
}

// String returns the reference as "<group>/<Kind>/<name>", the form of the
// object of an api.MetricsTarget.
func (o ObjectRef) String() string { return o.Kind.String() + "/" + o.Name }

// MetricsTarget names what the reported values belong to: the task group of a
// job (Job and Group), or a custom object (Object, with no Job and Group;
// ReportMetrics refuses a target that names both). The namespace of an object
// target is that of the object. An object of a cluster-scoped kind has none:
// the namespace is then only that of the request, where submit-metrics is
// checked as for any report, and the token also needs submit-metrics and read
// on the kind in the namespace "*", where cluster-scoped objects are
// authorized.
type MetricsTarget struct {
	Namespace string
	Job       string
	Group     string
	Object    *ObjectRef
}

// ReportOption changes how a report is sent.
type ReportOption func(*api.MetricsReport)

// WithTTL sets how long the reported values stay current. Without it the
// scaling policy that reads them decides.
func WithTTL(ttl time.Duration) ReportOption {
	return func(r *api.MetricsReport) { r.TTL = ttl }
}

// ReportMetrics reports values measured for a task group or a custom object,
// for its scaling policies to read. The controller needs a token with the
// "submit-metrics" capability in the namespace of the target (or "write"), and
// for an object read on its kind too. It returns an error wrapping
// ErrThrottled when the servers throttle it: a target may be reported once per
// second, so a controller that reports on every reconcile should expect it and
// report again on its next pass.
func (c *Controller) ReportMetrics(ctx context.Context, target MetricsTarget, values map[string]float64, opts ...ReportOption) error {
	if target.Object != nil && (target.Job != "" || target.Group != "") {
		return fmt.Errorf("metrics target %s names both an object and a task group (%s/%s)",
			target.Object, target.Job, target.Group)
	}
	r := &api.MetricsReport{
		Namespace: target.Namespace,
		Target:    target.api(),
		Values:    values,
	}
	for _, opt := range opts {
		opt(r)
	}
	return c.backend.ReportMetrics(ctx, r)
}

// BacklogShare returns the part of a shared backlog that belongs to region:
// total times the weight of region over the sum of all weights. The total is a
// count, so it must be finite and not negative. Every weight must be finite
// and not negative, and the weight of region must be positive, so a region
// that is not part of the share (unknown, or weighted zero) gets an error and
// not a zero. Errors name the region.
func BacklogShare(total float64, weights map[string]float64, region string) (float64, error) {
	if math.IsNaN(total) || math.IsInf(total, 0) || total < 0 {
		return 0, fmt.Errorf("backlog share of region %q: total %v is not a finite, non-negative count", region, total)
	}
	sum := 0.0
	for name, w := range weights {
		if math.IsNaN(w) || math.IsInf(w, 0) || w < 0 {
			return 0, fmt.Errorf("backlog share of region %q: weight %v of region %q is not finite and non-negative", region, w, name)
		}
		sum += w
	}
	w, ok := weights[region]
	if !ok {
		return 0, fmt.Errorf("backlog share of region %q: no weight for the region", region)
	}
	if w <= 0 {
		return 0, fmt.Errorf("backlog share of region %q: the region has no positive weight", region)
	}
	if math.IsInf(sum, 0) {
		return 0, fmt.Errorf("backlog share of region %q: the weights sum to infinity", region)
	}
	return total * (w / sum), nil
}

// ReportMetricsShare reports values for the operator's own region, region,
// where every value is a total of a backlog shared by the regions of weights:
// each value is multiplied by the share of region (see BacklogShare). It makes
// one ReportMetrics call, through the client of this controller, so the report
// goes to the region that client talks to; the helper routes nowhere else. It
// returns an error, and reports nothing, when region has no share. Errors name
// the region.
func (c *Controller) ReportMetricsShare(ctx context.Context, target MetricsTarget, values map[string]float64,
	weights map[string]float64, region string, opts ...ReportOption) error {
	// Check the region and the weights once, so that a call with no values
	// still fails for a region outside the share.
	if _, err := BacklogShare(1, weights, region); err != nil {
		return err
	}
	scaled := make(map[string]float64, len(values))
	for name, v := range values {
		share, err := BacklogShare(v, weights, region)
		if err != nil {
			return fmt.Errorf("metric %q: %w", name, err)
		}
		scaled[name] = share
	}
	if err := c.ReportMetrics(ctx, target, scaled, opts...); err != nil {
		return fmt.Errorf("report share of region %q: %w", region, err)
	}
	return nil
}

func (b *apiBackend) ReportMetrics(ctx context.Context, r *api.MetricsReport) error {
	ctx, cancel := b.limit(ctx, 0)
	defer cancel()
	w := (&api.WriteOptions{Namespace: r.Namespace}).WithContext(ctx)
	_, err := b.client.Metrics().Report(r, w)
	if IsThrottled(err) {
		target := r.Target.Object
		if target == "" {
			target = r.Target.Job + "/" + r.Target.Group
		}
		return fmt.Errorf("metrics %s/%s: %w: %w", r.Namespace, target, ErrThrottled, err)
	}
	return err
}

// api returns the target as the API has it.
func (t MetricsTarget) api() api.MetricsTarget {
	if t.Object != nil {
		return api.MetricsTarget{Object: t.Object.String()}
	}
	return api.MetricsTarget{Job: t.Job, Group: t.Group}
}
