// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import "time"

// MetricsTarget names what reported values belong to: a task group of a job,
// or a custom object. A group target sets Job and Group, an object target sets
// Object only.
type MetricsTarget struct {
	Job string `json:",omitempty"`

	// Group is the name of a task group of the job.
	Group string `json:",omitempty"`

	// Object is "<group>/<Kind>/<name>": the API group and the kind of the
	// object and its name, such as "db.example.com/PostgresCluster/billing".
	// The report needs the capability submit-metrics and read on the kind of
	// the object, and only the values of the objects a scaling policy scales
	// are kept.
	Object string `json:",omitempty"`
}

// MetricsReport reports the values an operator measured for a target, for a
// scaling policy to read.
type MetricsReport struct {
	Namespace string
	Target    MetricsTarget

	// Values maps a value name (1 to 64 characters of a-z, 0-9 and _) to its
	// value.
	Values map[string]float64

	// TTL is how long the values stay current, in nanoseconds on the wire like
	// every duration of this package; 0 takes the default of the reading
	// policy. Use time.Second, time.Minute and so on to set it.
	TTL time.Duration `json:",omitempty"`
}

// Metrics is used to report metrics to the servers.
type Metrics struct {
	client *Client
}

// Metrics returns a handle on the metrics report endpoint.
func (c *Client) Metrics() *Metrics {
	return &Metrics{client: c}
}

// Report sends the values of r to the servers. A target may be reported once
// per second; a report that comes sooner is refused with a 429 response
// (UnexpectedResponseError with that status code), and so is one that
// exceeds the budget of the caller. The report is published on the system
// bus: a cluster without a bus refuses it with a 503 response.
//
// The namespace of q, when set, overrides r.Namespace; otherwise r.Namespace,
// when set, overrides the namespace of the client.
func (m *Metrics) Report(r *MetricsReport, q *WriteOptions) (*WriteMeta, error) {
	if r != nil && r.Namespace != "" && (q == nil || q.Namespace == "") {
		opts := WriteOptions{}
		if q != nil {
			opts = *q
		}
		opts.Namespace = r.Namespace
		q = &opts
	}
	var out struct{}
	return m.client.put("/v1/metrics/report", r, &out, q)
}
