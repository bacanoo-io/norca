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

// ObjectRef names a custom object: its kind and its name.
type ObjectRef struct {
	Kind Kind
	Name string
}

// String returns the reference as "<group>/<Kind>/<name>", the form of the
// object of an api.MetricsTarget.
func (o ObjectRef) String() string { return o.Kind.String() + "/" + o.Name }

// MetricsTarget names what the reported values belong to: the task group of a
// job (Job and Group), or a custom object (Object, with no Job and Group). The
// namespace of an object target is that of the object, and is ignored for an
// object of a cluster-scoped kind.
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

func (b *apiBackend) ReportMetrics(ctx context.Context, r *api.MetricsReport) error {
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
