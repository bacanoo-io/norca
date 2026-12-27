// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// execDaemon is a daemon for which a command has ended only after some questions, or
// never.
func execDaemon(t *testing.T, questions int32) *fakeDaemon {
	var asked atomic.Int32
	return newFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request, call string) {
		switch call {
		case "POST /containers/c1/exec":
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"Id":"e1"}`)
		case "POST /exec/e1/start":
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/vnd.docker.raw-stream\r\n\r\n")
				_ = conn.Close()
			}
		case "GET /exec/e1/json":
			if questions < 0 || asked.Add(1) <= questions {
				fmt.Fprint(w, `{"ID":"e1","Running":true,"ExitCode":null}`)
				return
			}
			fmt.Fprint(w, `{"ID":"e1","Running":false,"ExitCode":1}`)
		}
	})
}

// The result of a command is the one that it ended with: the output can end first.
func TestTaskHandle_Exec_WaitsForResult(t *testing.T) {
	ci.Parallel(t)
	res, err := fakeHandle(t, execDaemon(t, 2)).Exec(context.Background(), "false", nil)
	must.NoError(t, err)
	must.Eq(t, 1, res.ExitResult.ExitCode)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = fakeHandle(t, execDaemon(t, -1)).Exec(ctx, "false", nil)
	must.ErrorIs(t, err, context.DeadlineExceeded)
}

// A container is stopped also when the signal of the job could not be sent.
func TestTaskHandle_Kill_SignalFails(t *testing.T) {
	ci.Parallel(t)
	for _, slow := range []bool{false, true} {
		daemon := newFakeDaemon(t, func(w http.ResponseWriter, r *http.Request, call string) {
			switch call {
			case "POST /containers/c1/kill":
				if slow {
					<-r.Context().Done()
					return
				}
				http.Error(w, "busy", http.StatusInternalServerError)
			case "POST /containers/c1/stop":
				w.WriteHeader(http.StatusNoContent)
			}
		})
		must.NoError(t, fakeHandle(t, daemon).Kill(500*time.Millisecond, "SIGINT"))
		must.Eq(t, 1, daemon.count("POST /containers/c1/stop"))
	}
}
