// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"errors"
	"sync"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shoenig/test/must"
)

func TestClient_HeartbeatRestoredNode(t *testing.T) {
	ci.Parallel(t)

	must.False(t, heartbeatRestoredNode(0, true), must.Sprint("no status change"))
	must.False(t, heartbeatRestoredNode(12, false), must.Sprint("the first heartbeat"))
	must.True(t, heartbeatRestoredNode(12, true))
}

// flakyReasserter fails the first tries of Reassert.
type flakyReasserter struct {
	serviceregistration.Handler
	mu    sync.Mutex
	fail  int
	calls int
}

func (f *flakyReasserter) Reassert() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.calls <= f.fail {
		return errors.New("no servers")
	}
	return nil
}

func TestClient_ReassertServices(t *testing.T) {
	ci.Parallel(t)

	fake := &flakyReasserter{fail: 2}
	c := &Client{nomadService: fake, logger: testlog.HCLogger(t), shutdownCh: make(chan struct{})}
	c.reassertServices() // waits 1 s and 2 s between the tries
	must.Eq(t, 3, fake.calls)

	// a shut down client stops trying
	fake = &flakyReasserter{fail: serviceReassertTries}
	c = &Client{nomadService: fake, logger: testlog.HCLogger(t), shutdownCh: make(chan struct{})}
	close(c.shutdownCh)
	c.reassertServices()
	must.Eq(t, 1, fake.calls)
}
