// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package executor

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

// userStream is the stream of a user who only looks at the output.
type userStream struct {
	ctx context.Context

	mu     sync.Mutex
	output strings.Builder
}

func (s *userStream) Recv() (*drivers.ExecTaskStreamingRequestMsg, error) {
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

func (s *userStream) Send(m *drivers.ExecTaskStreamingResponseMsg) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.Stdout != nil {
		s.output.Write(m.Stdout.Data)
	}
	return s.ctx.Err()
}

func (s *userStream) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.output.String()
}

// The command of an exec session, and the processes that it has started, end
// with the context of the session.
func TestExecutor_ExecStreaming_EndOfContext(t *testing.T) {
	ci.Parallel(t)
	testutil.ExecCompatible(t)

	for name, factory := range executorFactories {
		for _, tty := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, tty %v", name, tty), func(t *testing.T) {
				testExecCmd := testExecutorCommand(t)
				execCmd := testExecCmd.command
				defer testExecCmd.allocDir.Destroy()
				execCmd.Cmd = "/bin/sleep"
				execCmd.Args = []string{"300"}
				factory.configureExecCmd(t, execCmd)

				executor := factory.new(testlog.HCLogger(t), 0)
				defer executor.Shutdown("SIGKILL", 0)
				_, err := executor.Launch(execCmd)
				must.NoError(t, err)

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				stream := &userStream{ctx: ctx}
				done := make(chan error, 1)
				// 397 marks the processes of this session on the host
				seconds := fmt.Sprintf("397%d", time.Now().UnixNano()%1e6)
				go func() {
					done <- executor.ExecStreaming(ctx, []string{"/bin/sh", "-c",
						"/bin/sleep " + seconds + " & echo ready; /bin/sleep " + seconds}, tty, stream)
				}()
				waitUntil(t, "the command runs", func() bool {
					return strings.Contains(stream.text(), "ready") && len(runningWith(t, seconds)) >= 2
				})

				cancel()
				select {
				case err := <-done:
					must.ErrorIs(t, err, context.Canceled)
				case <-time.After(10 * time.Second):
					t.Fatal("the session goes on after its context")
				}
				waitUntil(t, "the command has ended", func() bool { return len(runningWith(t, seconds)) == 0 })
			})
		}
	}
}

func waitUntil(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !f(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

// runningWith returns the running processes of the host with arg in their
// command line.
func runningWith(t *testing.T, arg string) (pids []string) {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	must.NoError(t, err)
	for _, e := range entries {
		// a zombie has no command line
		if cmdline, err := os.ReadFile("/proc/" + e.Name() + "/cmdline"); err == nil && strings.Contains(string(cmdline), arg) {
			pids = append(pids, e.Name())
		}
	}
	return pids
}

// Killing the processes of a session that has ended is no error.
func TestKillSession_Ended(t *testing.T) {
	ci.Parallel(t)
	must.NoError(t, killSession(1<<22+1))
	must.ErrorIs(t, syscall.Kill(-(1<<22+1), 0), syscall.ESRCH)
}
