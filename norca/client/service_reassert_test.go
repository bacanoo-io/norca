// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestClient_HeartbeatRestoredNode(t *testing.T) {
	ci.Parallel(t)

	must.False(t, heartbeatRestoredNode(0, true), must.Sprint("no status change"))
	must.False(t, heartbeatRestoredNode(12, false), must.Sprint("the first heartbeat"))
	must.True(t, heartbeatRestoredNode(12, true))
}
