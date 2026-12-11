// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

func TestTaskGroupMetrics_Canonicalize(t *testing.T) {
	testutil.Parallel(t)

	m := &TaskGroupMetrics{Port: "http", Include: []string{"a"}}
	m.Canonicalize()
	must.Eq(t, "/metrics", *m.Path)
	must.Eq(t, "prometheus", *m.Format)
	must.Nil(t, m.Interval)

	// Values the user set are kept.
	m = &TaskGroupMetrics{Path: pointerOf("/m"), Format: pointerOf("json"), Interval: pointerOf(5 * time.Second)}
	m.Canonicalize()
	must.Eq(t, "/m", *m.Path)
	must.Eq(t, "json", *m.Format)
	must.Eq(t, 5*time.Second, *m.Interval)

	var nilM *TaskGroupMetrics
	nilM.Canonicalize()
}

func TestTaskGroup_Canonicalize_Metrics(t *testing.T) {
	testutil.Parallel(t)

	job := &Job{ID: pointerOf("j"), Name: pointerOf("j"), Type: pointerOf("service")}
	g := NewTaskGroup("g", 1)
	g.Metrics = &TaskGroupMetrics{Port: "http", Include: []string{"a"}}
	g.Canonicalize(job)
	must.Eq(t, "/metrics", *g.Metrics.Path)

	g = NewTaskGroup("g", 1)
	g.Canonicalize(job)
	must.Nil(t, g.Metrics)
}
