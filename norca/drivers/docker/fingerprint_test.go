// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

// TestDockerDriver_FingerprintHealth asserts that docker reports healthy
// whenever Docker is supported.
//
// In Linux CI and AppVeyor Windows environment, it should be enabled.
func TestDockerDriver_FingerprintHealth(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	d := NewDockerDriver(ctx, testlog.HCLogger(t)).(*Driver)

	fp := d.buildFingerprint()
	must.Eq(t, drivers.HealthStateHealthy, fp.Health)
}

// TestDockerDriver_NonRoot_CGV2 tests that the docker drivers is not enabled
// when running as a non-root user on a machine with a v2 cgroups controller.
func TestDockerDriver_NonRoot_CGV2(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)
	testutil.CgroupsCompatibleV2(t)
	testutil.RequireNonRoot(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	d := NewDockerDriver(ctx, testlog.HCLogger(t)).(*Driver)

	fp := d.buildFingerprint()
	must.Eq(t, drivers.HealthStateUndetected, fp.Health)
	must.Eq(t, drivers.DriverRequiresRootMessage, fp.HealthDescription)
}

// A daemon that takes the connection and does not answer makes the driver unhealthy
// after some seconds.
func TestDriver_Fingerprint_DaemonHangs(t *testing.T) {
	ci.Parallel(t)
	daemon := newFakeDaemon(t, func(_ http.ResponseWriter, r *http.Request, _ string) { <-r.Context().Done() })
	d := daemon.driver(t)
	d.setDetected(true)
	start := time.Now()
	must.Eq(t, drivers.HealthStateUnhealthy, d.buildFingerprint().Health)
	must.Less(t, 20*time.Second, time.Since(start))
}

// The GPU runtime is not used any more once Docker does not have it.
func TestDriver_Fingerprint_GPURuntimeGone(t *testing.T) {
	ci.Parallel(t)
	var gone atomic.Bool
	daemon := newFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request, call string) {
		switch {
		case call == "GET /info" && !gone.Load():
			fmt.Fprint(w, `{"Runtimes":{"nvidia":{}}}`)
		case call == "GET /networks":
			fmt.Fprint(w, `[]`)
		default:
			fmt.Fprint(w, `{}`)
		}
	})
	d := daemon.driver(t)
	d.config.GPURuntimeName, d.config.allowRuntimes = "nvidia", map[string]struct{}{"nvidia": {}}
	task := &drivers.TaskConfig{Name: "web", AllocID: "a1", AllocDir: t.TempDir(), Resources: basicResources,
		DeviceEnv: map[string]string{nvidiaVisibleDevices: "1"}, Env: map[string]string{}}
	start := func() error {
		d.buildFingerprint()
		_, err := d.createContainerConfig(task, &TaskConfig{CapDrop: []string{"all"}}, "i1")
		return err
	}
	must.NoError(t, start())
	gone.Store(true)
	must.ErrorContains(t, start(), "was not found")
}

// The capabilities belong to one driver, not to all of the process.
func TestDriver_Capabilities_Own(t *testing.T) {
	ci.Parallel(t)
	first := &Driver{config: &DriverConfig{DisableLogCollection: true}}
	a, err := first.Capabilities()
	must.NoError(t, err)
	b, err := (&Driver{config: &DriverConfig{}}).Capabilities()
	must.NoError(t, err)
	must.True(t, a.DisableLogCollection)
	must.False(t, b.DisableLogCollection)
}
