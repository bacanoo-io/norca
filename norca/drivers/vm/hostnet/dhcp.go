// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package hostnet

import (
	"context"
	"errors"
	"io"
	"os"
	"syscall"

	"github.com/hashicorp/go-hclog"
	"golang.org/x/time/rate"
)

// A guest needs two answers when it starts. One that asks without a pause gets no
// more than these, so it cannot keep the client busy. What it sends meanwhile waits
// in the socket, or is lost there.
const (
	requestsPerSecond = 10
	requestsAtOnce    = 20
)

// maxRequest is longer than any request. A frame that is not whole is not answered.
const maxRequest = 2048

// server answers DHCP for one guest, until it is closed.
type server struct {
	conn io.ReadWriteCloser
	stop context.CancelFunc
	done chan struct{}
}

// serve answers the requests that come from conn, one frame with each Read. It takes
// conn over.
func serve(log hclog.Logger, conn io.ReadWriteCloser, l *lease) *server {
	ctx, cancel := context.WithCancel(context.Background())
	s := &server{conn: conn, stop: cancel, done: make(chan struct{})}
	go s.run(ctx, log, l)
	return s
}

// close returns when nothing is answered any more.
func (s *server) close() {
	s.stop()
	_ = s.conn.Close()
	<-s.done
}

func (s *server) run(ctx context.Context, log hclog.Logger, l *lease) {
	defer close(s.done)
	limit := rate.NewLimiter(requestsPerSecond, requestsAtOnce)
	frame := make([]byte, maxRequest)
	last := ""
	for {
		if limit.Wait(ctx) != nil {
			return
		}
		n, err := s.conn.Read(frame)
		if err == nil {
			// What a guest sends does not go into the log.
			if answer, ok := reply(frame[:n], l); ok {
				_, err = s.conn.Write(answer)
			}
		}
		switch {
		case err == nil:
			last = ""
		case ctx.Err() != nil || errors.Is(err, os.ErrClosed) || errors.Is(err, io.EOF):
			return
		case errors.Is(err, syscall.ENETDOWN):
			// The card was down for a moment. The socket works again when it is up.
		case err.Error() != last:
			last = err.Error()
			log.Warn("failed to answer DHCP of a VM, trying again", "error", err)
		}
	}
}
