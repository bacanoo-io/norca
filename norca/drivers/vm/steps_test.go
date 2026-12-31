// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !release

package vm

import (
	"context"
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

// An agent that waits at a step makes nothing after it. This is for the tests of a whole agent.
func TestWaitAt(t *testing.T) {
	t.Setenv(waitAtVar, "network")
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		done := make(chan error)
		go func() {
			_, _, err := a.StartTask(cfg)
			done <- err
		}()
		select {
		case <-done:
			t.Fatal("the start did not wait")
		case <-time.After(time.Hour):
		}
		must.SliceLen(t, 1, h.disks.owners())
		must.Zero(t, h.net.Calls("Connect"))
		a.stop()
		must.ErrorIs(t, <-done, context.Canceled)
	})
}
