// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// consoleOutput is an output that a test reads while a command writes to it.
type consoleOutput struct {
	lock sync.Mutex
	buf  bytes.Buffer
}

func (c *consoleOutput) Write(p []byte) (int, error) {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.buf.Write(p)
}

func (c *consoleOutput) String() string {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.buf.String()
}

// waitForExit returns the exit code of a command that is on its way out.
func waitForExit(t *testing.T, exited <-chan int, output fmt.Stringer) int {
	t.Helper()
	select {
	case code := <-exited:
		return code
	case <-time.After(testutil.Timeout(20 * time.Second)):
		t.Fatalf("the command does not end, its output: %q", output)
		return 0
	}
}

// TestAllocLogsCommand_Follow_BothStreams follows a task that writes to stdout
// and stderr. Without a flag for the stream both are shown, each on the output
// of its own, until the user interrupts the command.
//
// It is not parallel: the interrupt goes to the process of the tests, and the
// other commands that wait for one would get it too.
func TestAllocLogsCommand_Follow_BothStreams(t *testing.T) {
	ci.SkipWithoutMount(t) // its task must run
	if runtime.GOOS == "windows" {
		t.Skip("a process can not interrupt itself on Windows")
	}

	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()
	waitForNodes(t, client)

	const jobID = "both-streams"
	job := testJob(jobID)
	job.TaskGroups[0].Tasks[0].
		SetConfig("run_for", "10m").
		SetConfig("stdout_string", "to stdout\n").
		SetConfig("stdout_repeat", 100000).
		SetConfig("stdout_repeat_duration", "50ms").
		SetConfig("stderr_string", "to stderr\n").
		SetConfig("stderr_repeat", 100000).
		SetConfig("stderr_repeat_duration", "50ms")
	_, _, err := client.Jobs().Register(job, nil)
	must.NoError(t, err)
	waitForJobAllocsStatus(t, client, jobID, api.AllocClientStatusRunning, "")
	allocID := getAllocFromJob(t, client, jobID)

	var stdout, stderr consoleOutput
	cmd := &AllocLogsCommand{Meta: Meta{Ui: &cli.BasicUi{Writer: &stdout, ErrorWriter: &stderr}}}
	exited := make(chan int, 1)
	go func() { exited <- cmd.Run([]string{"-address=" + url, "-f", allocID}) }()

	testutil.WaitForResult(func() (bool, error) {
		select {
		case code := <-exited:
			t.Fatalf("the command ended with %d: %q", code, stderr.String())
		default:
		}
		out, errOut := stdout.String(), stderr.String()
		return strings.Count(out, "to stdout\n") >= 3 && strings.Count(errOut, "to stderr\n") >= 3,
			fmt.Errorf("stdout %q, stderr %q", out, errOut)
	}, func(err error) {
		t.Fatalf("both streams should be followed: %v", err)
	})

	self, err := os.FindProcess(os.Getpid())
	must.NoError(t, err)
	must.NoError(t, self.Signal(os.Interrupt))
	must.Zero(t, waitForExit(t, exited, &stderr))

	must.StrNotContains(t, stdout.String(), "stderr")
	must.StrNotContains(t, stderr.String(), "stdout")
}

// TestAllocLogsCommand_Follow_StreamBreaks loses the connection of one of the
// two streams. The command ends with an error, as the user would not notice
// that the output of only one stream goes on.
func TestAllocLogsCommand_Follow_StreamBreaks(t *testing.T) {
	ci.Parallel(t)

	for _, breaks := range []string{api.FSLogNameStdout, api.FSLogNameStderr} {
		t.Run(breaks, func(t *testing.T) {
			ci.Parallel(t)

			alloc := &api.Allocation{
				ID:        "5d3a1f6e-0a35-4d3f-9b0b-7f4d6f0c2a11",
				Namespace: api.DefaultNamespace,
				TaskGroup: "group1",
				Job:       testJob("one-breaks"),
			}

			broken, done := make(chan struct{}), make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/allocations":
					_ = json.NewEncoder(w).Encode([]*api.AllocationListStub{{ID: alloc.ID, Namespace: alloc.Namespace}})
				case "/v1/allocation/" + alloc.ID:
					_ = json.NewEncoder(w).Encode(alloc)
				case "/v1/client/fs/logs/" + alloc.ID:
					stream := r.URL.Query().Get("type")
					_ = json.NewEncoder(w).Encode(&api.StreamFrame{File: stream, Data: []byte("to " + stream + "\n")})
					w.(http.Flusher).Flush()
					if stream != breaks {
						<-done
						return
					}
					<-broken
					// Ends the response in the middle, as a lost connection does.
					panic(http.ErrAbortHandler)
				default:
					// The node of the allocation has no address, so the
					// streams go through this server.
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			defer close(done)

			var stdout, stderr consoleOutput
			cmd := &AllocLogsCommand{Meta: Meta{Ui: &cli.BasicUi{Writer: &stdout, ErrorWriter: &stderr}}}
			exited := make(chan int, 1)
			go func() { exited <- cmd.Run([]string{"-address=" + srv.URL, "-f", alloc.ID}) }()

			testutil.WaitForResult(func() (bool, error) {
				out, errOut := stdout.String(), stderr.String()
				return out == "to stdout\n" && errOut == "to stderr\n", fmt.Errorf("stdout %q, stderr %q", out, errOut)
			}, func(err error) {
				t.Fatalf("both streams should be followed: %v", err)
			})

			close(broken)
			must.One(t, waitForExit(t, exited, &stderr))
			must.StrContains(t, stderr.String(), "received an error from "+breaks+" log stream")
		})
	}
}
