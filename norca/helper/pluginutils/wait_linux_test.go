// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package pluginutils

import (
	"context"
	"syscall"
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

func TestWaitExit(t *testing.T) {
	for _, reattached := range []bool{false, true} {
		name := "child"
		if reattached {
			name = "reattached"
		}
		t.Run(name, func(t *testing.T) {
			client, pid := startPlugin(t, nil)
			if reattached {
				client, _ = startPlugin(t, client.ReattachConfig())
			}

			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			must.False(t, WaitExit(ctx, client))

			ended := make(chan bool, 1)
			go func() { ended <- WaitExit(context.Background(), client) }()
			must.NoError(t, syscall.Kill(pid, syscall.SIGKILL))
			select {
			case ok := <-ended:
				must.True(t, ok)
			case <-time.After(10 * time.Second):
				t.Fatal("the end of the process was not noticed")
			}
			must.True(t, client.Exited())
			must.True(t, WaitExit(context.Background(), client))
		})
	}
}
