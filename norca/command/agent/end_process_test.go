// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bytes"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
)

// The process ends with the reason in the log, and an open HTTP connection is
// closed by then.
func TestProcessEnder_ClosesHTTP(t *testing.T) {
	ci.Parallel(t)
	httpTest(t, nil, func(s *TestAgent) {
		addr := s.Server.listener.Addr().String()
		conn, err := net.Dial("tcp", addr)
		must.NoError(t, err)
		defer conn.Close()
		_, err = io.WriteString(conn, "GET /v1/agent/health HTTP/1.1\r\nHost: x\r\n\r\n")
		must.NoError(t, err)
		_, err = conn.Read(make([]byte, 1)) // the server has the connection
		must.NoError(t, err)

		var log bytes.Buffer
		var ui, codes = "", []int(nil)
		p := &processEnder{
			exit:   func(code int) { codes = append(codes, code) },
			logger: hclog.New(&hclog.LoggerOptions{Output: &log}),
			errOut: func(msg string) { ui = msg },
		}
		p.setHTTPServers([]*HTTPServer{s.Server})
		p.end("the disk is away")

		must.Eq(t, []int{1}, codes)
		must.StrContains(t, log.String(), "[ERROR]")
		must.StrContains(t, log.String(), "the disk is away")
		must.StrContains(t, ui, "the disk is away")

		must.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
		_, err = io.Copy(io.Discard, conn)
		var timeout net.Error
		must.False(t, errors.As(err, &timeout) && timeout.Timeout(), must.Sprint("the connection is still open"))
		_, err = net.DialTimeout("tcp", addr, time.Second)
		must.Error(t, err)
	})
}

// blockedWriter is a log on a disk that does not answer.
type blockedWriter struct{ free chan struct{} }

func (w blockedWriter) Write(p []byte) (int, error) {
	<-w.free
	return len(p), nil
}

func TestProcessEnder_LogHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := blockedWriter{make(chan struct{})}
		defer close(w.free)
		var codes []int
		p := &processEnder{
			exit:   func(code int) { codes = append(codes, code) },
			logger: hclog.New(&hclog.LoggerOptions{Output: w}),
			errOut: func(string) {},
		}
		start := time.Now()
		p.end("the disk is away")
		must.Eq(t, []int{1}, codes)
		must.Eq(t, endProcessLimit, time.Since(start))
	})
}

// The server of an agent command gets the end of the process, and only when the
// command has an exit.
func TestCommand_EndProcess(t *testing.T) {
	ci.Parallel(t)
	for _, withExit := range []bool{true, false} {
		var lock sync.Mutex
		var codes []int
		ui := cli.NewMockUi()
		cmd := &Command{Ui: ui}
		if withExit {
			cmd.Exit = func(code int) {
				lock.Lock()
				defer lock.Unlock()
				codes = append(codes, code)
			}
		}
		// Again with other ports when one of them is taken, as TestAgent does.
		var err error
		for range 5 {
			ports := ci.PortAllocator.Grab(5)
			conf := DevConfig(nil)
			conf.Client.Enabled = false
			conf.Ports = &Ports{HTTP: ports[0], RPC: ports[1], Serf: ports[2], Bus: ports[3], BusCluster: ports[4]}
			must.NoError(t, conf.normalizeAddrs())
			if err = cmd.setupAgent(conf, testlog.HCLogger(t), io.Discard, nil); err == nil {
				break
			}
		}
		must.NoError(t, err)
		t.Cleanup(func() { _ = cmd.agent.Shutdown() })

		end := cmd.agent.server.GetConfig().EndProcess
		if !withExit {
			must.Nil(t, end)
			continue
		}
		must.NotNil(t, end)
		end("the disk is away")
		must.Eq(t, []int{1}, codes)
		must.StrContains(t, ui.ErrorWriter.String(), "the disk is away")
	}
}
