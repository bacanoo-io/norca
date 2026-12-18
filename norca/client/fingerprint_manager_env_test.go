// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/fingerprint"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	log "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// lateCloudFingerprint answers like a cloud fingerprinter whose metadata
// service is not up yet: failures first, then a detection.
type lateCloudFingerprint struct {
	fingerprint.StaticFingerprinter

	mu        sync.Mutex
	calls     int
	failFirst int    // calls that fail before the first detection
	errFirst  bool   // the failures are errors, not "not detected"
	detectAt  int    // 0: never detected
	attr      string // attribute set on detection
}

func (f *lateCloudFingerprint) Fingerprint(_ *fingerprint.FingerprintRequest, resp *fingerprint.FingerprintResponse) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.calls <= f.failFirst {
		if f.errFirst {
			return errors.New("metadata service unreachable")
		}
		return nil
	}
	if f.detectAt != 0 && f.calls >= f.detectAt {
		resp.AddAttribute(f.attr, "yes")
		resp.Detected = true
	}
	return nil
}

func (f *lateCloudFingerprint) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// newEnvTestManager returns a fingerprint manager that runs only env_aws,
// served by fp, with a fast retry schedule.
func newEnvTestManager(t *testing.T, fp fingerprint.Fingerprint) (*FingerprintManager, func() map[string]string) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Options = map[string]string{"fingerprint.allowlist": "env_aws"}

	var mu sync.Mutex
	attrs := map[string]string{}
	update := func(resp *fingerprint.FingerprintResponse) *structs.Node {
		mu.Lock()
		defer mu.Unlock()
		for k, v := range resp.Attributes {
			attrs[k] = v
		}
		return nil
	}
	shutdownCh := make(chan struct{})
	t.Cleanup(func() { close(shutdownCh) })

	fm := NewFingerprintManager(nil, func() *config.Config { return cfg },
		&structs.Node{Attributes: map[string]string{}}, shutdownCh, update, testlog.HCLogger(t))
	fm.newFingerprint = func(name string, _ log.Logger) (fingerprint.Fingerprint, error) {
		must.Eq(t, "env_aws", name)
		return fp, nil
	}
	fm.envRetry = envRetrySchedule{base: 10 * time.Millisecond, limit: 40 * time.Millisecond, attempts: 4}

	snapshot := func() map[string]string {
		mu.Lock()
		defer mu.Unlock()
		out := make(map[string]string, len(attrs))
		for k, v := range attrs {
			out[k] = v
		}
		return out
	}
	return fm, snapshot
}

func TestFingerprintManager_EnvRetry(t *testing.T) {
	ci.Parallel(t)

	t.Run("not detected at start, detected later", func(t *testing.T) {
		fp := &lateCloudFingerprint{failFirst: 2, detectAt: 3, attr: "platform.aws.ami-id"}
		fm, attrs := newEnvTestManager(t, fp)
		must.NoError(t, fm.Run())

		must.Wait(t, wait.InitialSuccess(
			wait.BoolFunc(func() bool { return attrs()["platform.aws.ami-id"] == "yes" }),
			wait.Timeout(5*time.Second), wait.Gap(10*time.Millisecond)))
		must.Eq(t, 3, fp.callCount())
	})

	t.Run("error at start does not stop the start", func(t *testing.T) {
		fp := &lateCloudFingerprint{failFirst: 1, errFirst: true, detectAt: 2, attr: "platform.aws.ami-id"}
		fm, attrs := newEnvTestManager(t, fp)
		must.NoError(t, fm.Run())

		must.Wait(t, wait.InitialSuccess(
			wait.BoolFunc(func() bool { return attrs()["platform.aws.ami-id"] == "yes" }),
			wait.Timeout(5*time.Second), wait.Gap(10*time.Millisecond)))
	})

	t.Run("retries are bounded", func(t *testing.T) {
		fp := &lateCloudFingerprint{}
		fm, _ := newEnvTestManager(t, fp)
		must.NoError(t, fm.Run())

		// one try at start and four retries, then no more
		must.Wait(t, wait.InitialSuccess(
			wait.BoolFunc(func() bool { return fp.callCount() == 5 }),
			wait.Timeout(5*time.Second), wait.Gap(10*time.Millisecond)))
		time.Sleep(200 * time.Millisecond)
		must.Eq(t, 5, fp.callCount())
	})
}

func TestEnvRetrySchedule_Wait(t *testing.T) {
	ci.Parallel(t)

	var total time.Duration
	var got []time.Duration
	for i := 0; i < defaultEnvRetrySchedule.attempts; i++ {
		d := defaultEnvRetrySchedule.wait(i)
		got = append(got, d)
		total += d
	}
	must.Eq(t, []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second,
		16 * time.Second, 30 * time.Second, 30 * time.Second}, got)
	must.Eq(t, 90*time.Second, total)
}
