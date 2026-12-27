// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/csi/fake"
)

// busyPlugin is healthy, but needs some time, and some tries, to say what it is.
type busyPlugin struct {
	fake.Client
	delay    time.Duration
	failures int
}

func (p *busyPlugin) PluginGetInfo(ctx context.Context) (string, string, error) {
	select {
	case <-time.After(p.delay):
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
	if p.failures > 0 {
		p.failures--
		return "", "", errors.New("not yet")
	}
	return "vendor", "1.2.3", nil
}

// Only the health timeout says how long a plugin may take for its first answers.
func TestCSIPluginSupervisorHook_SlowPlugin(t *testing.T) {
	wait := func(t *testing.T, delay time.Duration, failures int) (*pluginIdentity, error) {
		plugin := &busyPlugin{delay: delay, failures: failures}
		plugin.NextPluginProbeResponse = true
		h := &csiPluginSupervisorHook{
			logger: testlog.HCLogger(t),
			task: &structs.Task{CSIPluginConfig: &structs.TaskCSIPluginConfig{
				ID:            "plug",
				HealthTimeout: 30 * time.Second,
			}},
			eventEmitter: discardEvents{},
		}
		return h.waitForReady(t.Context(), plugin)
	}
	want := &pluginIdentity{name: "vendor", version: "1.2.3"}

	t.Run("slow answer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			info, err := wait(t, 12*time.Second, 0)
			must.NoError(t, err)
			must.Eq(t, *want, *info, must.Cmp(cmp.AllowUnexported(pluginIdentity{})))
		})
	})
	t.Run("answer at the third try", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			info, err := wait(t, time.Second, 2)
			must.NoError(t, err)
			must.Eq(t, *want, *info, must.Cmp(cmp.AllowUnexported(pluginIdentity{})))
		})
	})
	t.Run("no answer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			info, err := wait(t, time.Hour, 0)
			must.ErrorIs(t, err, context.DeadlineExceeded)
			must.Nil(t, info)
			must.Eq(t, 30*time.Second, time.Since(start))
		})
	})
}
