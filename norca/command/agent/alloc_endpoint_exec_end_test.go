// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"fmt"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/gorilla/websocket"
	"github.com/shoenig/test/must"
)

// goroutinesIn returns how many goroutines are in function.
func goroutinesIn(function string) int {
	buf := make([]byte, 16<<20)
	n := 0
	for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if strings.Contains(g, function) {
			n++
		}
	}
	return n
}

// An exec session ends in the agent and in the driver when its user is gone,
// and goes on when only the input has ended.
//
// The test looks at the goroutines of the process, so it isn't parallel: the
// parallel tests wait until it is over.
func TestAllocExec_EndsWithConnection(t *testing.T) {
	ci.SkipWithoutMount(t)
	const (
		session = "agent.(*HTTPServer).execStreamImpl("
		driver  = "drivers/mock.(*Driver).ExecTaskStreaming("
	)
	waitFor := func(t *testing.T, function string, want int) {
		t.Helper()
		var n int
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if n = goroutinesIn(function); n == want {
				return
			}
		}
		t.Fatalf("%d goroutines in %s, want %d", n, function, want)
	}

	cut := func(c *websocket.Conn) { _ = c.NetConn().Close() }
	closeTab := func(c *websocket.Conn) {
		_ = c.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseGoingAway, ""), time.Now().Add(time.Second))
		cut(c)
	}
	// "showinput" waits for the end of its input and writes it out then,
	// the other command writes for as long as the task runs
	quiet := map[string]any{"run_for": "1ms"}
	output := map[string]any{"run_for": "5m", "stdout_string": "line\n",
		"stdout_repeat": 1 << 20, "stdout_repeat_duration": "20ms"}

	for _, tc := range []struct {
		name, command string
		exec          map[string]any
		leave         func(*websocket.Conn)
	}{
		{"quiet command, connection cut", "showinput", quiet, cut},
		{"quiet command, tab closed", "showinput", quiet, closeTab},
		{"command with output, connection cut", "tail", output, cut},
	} {
		for _, tty := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, tty %v", tc.name, tty), func(t *testing.T) {
				httpTest(t, nil, func(s *TestAgent) {
					conn := dialExec(t, s, tc.command, tty, tc.exec)
					defer conn.Close()
					waitFor(t, driver, 1)

					tc.leave(conn)
					waitFor(t, driver, 0)
					waitFor(t, session, 0)
				})
			})
		}
	}

	t.Run("end of the input", func(t *testing.T) {
		httpTest(t, nil, func(s *TestAgent) {
			conn := dialExec(t, s, "showinput", false, quiet)
			defer conn.Close()
			must.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"stdin":{"data":"aGVsbG8="}}`)))
			must.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"stdin":{"close":true}}`)))

			var exited bool
			for !exited {
				must.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
				_, msg, err := conn.ReadMessage()
				must.NoError(t, err)
				exited = strings.Contains(string(msg), `"exited":true`)
			}
			waitFor(t, session, 0)
		})
	})
}

// dialExec runs command in a new allocation of the agent, whose mock driver
// answers with exec.
func dialExec(t *testing.T, s *TestAgent, command string, tty bool, exec map[string]any) *websocket.Conn {
	t.Helper()
	alloc := mockFSAlloc(s.client.NodeID(), map[string]any{"run_for": "5m", "exec_command": exec})
	addAllocToClient(s, alloc, runningClientAlloc)
	conn, _, err := websocket.DefaultDialer.Dial(fmt.Sprintf("ws://%s/v1/client/allocation/%s/exec?task=web&tty=%v&command=%s",
		s.Server.Addr, alloc.ID, tty, url.QueryEscape(`["`+command+`"]`)), nil)
	must.NoError(t, err)
	return conn
}
