// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package telemetry

import (
	"context"
	"syscall"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	sdklog "go.opentelemetry.io/otel/sdk/log"
)

// silentLogExporter is an exporter whose collector takes the request and
// does not answer until end is closed.
type silentLogExporter struct {
	started chan struct{}
	end     chan struct{}
}

func (e *silentLogExporter) Export(ctx context.Context, _ []sdklog.Record) error {
	select {
	case e.started <- struct{}{}:
	default:
	}
	select {
	case <-e.end:
	case <-ctx.Done():
	}
	return ctx.Err()
}

func (e *silentLogExporter) Shutdown(context.Context) error   { return nil }
func (e *silentLogExporter) ForceFlush(context.Context) error { return nil }

// While the collector does not answer, the records that wait for it cost no
// CPU. Not parallel: it measures the CPU time of the process.
func TestLogQueue_WaitingForCollector(t *testing.T) {
	cpu := func() time.Duration {
		var u syscall.Rusage
		must.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &u))
		return time.Duration(u.Utime.Nano() + u.Stime.Nano())
	}

	exp := &silentLogExporter{started: make(chan struct{}, 1), end: make(chan struct{})}
	queue := newLogQueue(exp, 2048, sdklog.WithExportInterval(10*time.Millisecond))
	// more than two batches: one is in the export, the others wait
	for range 2000 {
		var r sdklog.Record
		must.NoError(t, queue.OnEmit(t.Context(), &r))
	}
	<-exp.started

	before, start := cpu(), time.Now()
	time.Sleep(2 * time.Second)
	used, elapsed := cpu()-before, time.Since(start)
	close(exp.end)
	must.NoError(t, queue.Shutdown(t.Context()))
	must.Less(t, elapsed/4, used, must.Sprintf("CPU time used in %s of waiting", elapsed))
}
