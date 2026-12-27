// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package executor

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dproto "github.com/bacanoo-io/norca/norca/plugins/drivers/proto"
)

// openStream is the stream of a user who sends the input and then leaves it open.
type openStream struct {
	ctx    context.Context
	input  chan []byte
	exit   chan int32
	mu     sync.Mutex
	output strings.Builder
}

func (s *openStream) Recv() (*drivers.ExecTaskStreamingRequestMsg, error) {
	select {
	case data := <-s.input:
		return &drivers.ExecTaskStreamingRequestMsg{Stdin: &dproto.ExecTaskStreamingIOOperation{Data: data}}, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *openStream) Send(m *drivers.ExecTaskStreamingResponseMsg) error {
	if m.Exited {
		s.exit <- m.Result.ExitCode
	}
	if m.Stdout != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.output.Write(m.Stdout.Data)
	}
	return nil
}

// A command that ends has a result at once, also when the user could still send input, or has
// sent more than the command read.
func TestExecutor_ExecStreaming_InputOpen(t *testing.T) {
	ci.Parallel(t)
	testutil.ExecCompatible(t)

	for name, factory := range executorFactories {
		for _, tc := range []struct {
			name, script, output string
			inputs               []string
		}{
			{name: "no input", script: "exit 3"},
			{name: "some input", script: "read line; echo got $line; exit 3", output: "got text\n", inputs: []string{"text\n"}},
			{name: "too much input", script: "exit 3", inputs: []string{strings.Repeat("x", 1<<20), "more"}},
		} {
			t.Run(name+", "+tc.name, func(t *testing.T) {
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
				stream := &openStream{ctx: ctx, input: make(chan []byte, len(tc.inputs)), exit: make(chan int32, 1)}
				for _, in := range tc.inputs {
					stream.input <- []byte(in)
				}
				done := make(chan error, 1)
				go func() { done <- executor.ExecStreaming(ctx, []string{"/bin/sh", "-c", tc.script}, false, stream) }()
				select {
				case err := <-done:
					must.NoError(t, err)
				case <-time.After(5 * time.Second):
					t.Fatal("the session goes on after the end of its command")
				}
				must.Eq(t, 3, <-stream.exit)
				must.Eq(t, tc.output, stream.output.String())
			})
		}
	}
}

// Without logs the end of the main process is the end of the task, also when a child goes on.
func TestUniversalExecutor_NoLogs(t *testing.T) {
	ci.Parallel(t)
	for _, path := range []string{"", os.DevNull} {
		t.Run(fmt.Sprintf("path %q", path), func(t *testing.T) {
			testExecCmd := testExecutorCommand(t)
			execCmd := testExecCmd.command
			defer testExecCmd.allocDir.Destroy()
			execCmd.SetWriters(nil, nil)
			execCmd.StdoutPath, execCmd.StderrPath = path, path
			execCmd.Cmd = "/bin/sh"
			execCmd.Args = []string{"-c", "sleep 20 & exit 3"}

			executor := NewExecutor(testlog.HCLogger(t), 0)
			_, err := executor.Launch(execCmd)
			must.NoError(t, err)
			defer executor.Shutdown("SIGKILL", 0)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			state, err := executor.Wait(ctx)
			must.NoError(t, err)
			must.Eq(t, 3, state.ExitCode)
		})
	}
}

// The size of a terminal is changed while the session ends: the file is closed then, and its
// number may belong to another file.
func TestSetTTYSize(t *testing.T) {
	ci.Parallel(t)
	ptm, tty, err := pty.Open()
	must.NoError(t, err)
	defer tty.Close()
	must.NoError(t, setTTYSize(ptm, 33, 44))
	rows, cols, err := pty.Getsize(tty)
	must.NoError(t, err)
	must.Eq(t, []int{33, 44}, []int{rows, cols})

	done := make(chan struct{})
	go func() {
		defer close(done)
		for setTTYSize(ptm, 33, 44) == nil {
		}
	}()
	time.Sleep(10 * time.Millisecond)
	must.NoError(t, ptm.Close())
	<-done
	must.ErrorIs(t, setTTYSize(ptm, 33, 44), os.ErrClosed)
}
