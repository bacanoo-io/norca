// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
)

const (
	// endProcessLimit is how long the process waits for its last messages and
	// for its HTTP connections to be closed. The log can be on the disk that
	// does not answer.
	endProcessLimit = 2 * time.Second

	// endProcessCode is the exit code, other than 0 so that a service manager
	// starts the agent again.
	endProcessCode = 1
)

// processEnder ends the process of an agent that cannot be shut down
// (norca.Config.EndProcess). The clients of the node lose nothing by it: it is
// as after a crash, the tasks go on and the next agent finds them.
type processEnder struct {
	exit   func(code int)
	logger hclog.Logger
	errOut func(string)

	lock sync.Mutex
	http []*HTTPServer
}

// setHTTPServers sets the servers whose connections are closed. The server of
// Norca runs before they do.
func (p *processEnder) setHTTPServers(servers []*HTTPServer) {
	p.lock.Lock()
	defer p.lock.Unlock()
	p.http = servers
}

// end ends the process. Everything before the exit runs beside it and is given
// up after endProcessLimit, as each of these can wait for the disk.
func (p *processEnder) end(reason string) {
	p.lock.Lock()
	servers := p.http
	p.lock.Unlock()

	const msg = "the agent ends its process now, without a shutdown"
	var wg sync.WaitGroup
	wg.Go(func() { p.logger.Error(msg, "reason", reason) })
	wg.Go(func() { p.errOut(msg + ": " + reason) })
	for _, srv := range servers {
		wg.Go(func() {
			_ = srv.listener.Close()
			srv.open.closeAll()
		})
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(endProcessLimit):
	}
	p.exit(endProcessCode)
}
