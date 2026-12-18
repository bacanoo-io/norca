// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// recordingLifecycle records the restarts and kills of a task.
type recordingLifecycle struct {
	mu       sync.Mutex
	restarts []bool // the failure flag of each restart
	kills    int
}

func (l *recordingLifecycle) Restart(_ context.Context, _ *structs.TaskEvent, failure bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.restarts = append(l.restarts, failure)
	return nil
}

func (l *recordingLifecycle) Signal(*structs.TaskEvent, string) error { return nil }

func (l *recordingLifecycle) Kill(context.Context, *structs.TaskEvent) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.kills++
	return nil
}

func (l *recordingLifecycle) IsRunning() bool { return true }

type discardEvents struct{}

func (discardEvents) EmitEvent(*structs.TaskEvent) {}

// TestCSIPluginSupervisorHook_RestartsUnhealthyPlugin checks that a plugin
// that does not answer its probe in the health timeout is restarted under
// its restart policy, and probed again after each restart, rather than
// killed for good.
func TestCSIPluginSupervisorHook_RestartsUnhealthyPlugin(t *testing.T) {
	ci.Parallel(t)

	lifecycle := &recordingLifecycle{}
	h := &csiPluginSupervisorHook{
		logger: testlog.HCLogger(t),
		task: &structs.Task{CSIPluginConfig: &structs.TaskCSIPluginConfig{
			ID:            "plug",
			Type:          structs.CSIPluginTypeNode,
			HealthTimeout: 100 * time.Millisecond,
		}},
		socketPath:   filepath.Join(t.TempDir(), "csi.sock"), // nothing listens
		eventEmitter: discardEvents{},
		lifecycle:    lifecycle,
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ensureSupervisorLoop(ctx)
	}()

	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			lifecycle.mu.Lock()
			defer lifecycle.mu.Unlock()
			return len(lifecycle.restarts) >= 2
		}),
		wait.Timeout(5*time.Second),
		wait.Gap(20*time.Millisecond),
	), must.Sprint("the plugin was not restarted, or not probed again after a restart"))

	cancel()
	<-done

	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	must.Zero(t, lifecycle.kills)
	for _, failure := range lifecycle.restarts {
		must.True(t, failure, must.Sprint("a restart must count against the restart policy"))
	}
}
