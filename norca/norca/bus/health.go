// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
)

const (
	// healthInterval is how often the store of the bus is checked.
	healthInterval = 10 * time.Second

	// healthRoom is the room the disk must have before the bus is restarted
	// after a write failed: about a block of a stream.
	healthRoom = 8 << 20

	// healthRestartMin and healthRestartMax bound the wait between two
	// restarts: a restart that did not help, or that helps only for a
	// moment, closes the connections for nothing.
	healthRestartMin = 30 * time.Second
	healthRestartMax = 10 * time.Minute
)

// healthLoop looks for streams that NATS stopped because a write failed, a
// full disk above all. NATS uses such a stream again only after a restart,
// and a clustered JetStream stops as a whole. The state of the bus says it,
// and the embedded server is restarted once the disk takes writes again.
func (s *Server) healthLoop() {
	ticker := time.NewTicker(healthInterval)
	defer ticker.Stop()
	var restarted time.Time
	wait := healthRestartMin
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
		}
		ns, err := s.running()
		if err != nil {
			continue // its start is tried again anyway
		}
		problem := storeProblem(ns)
		if s.setProblem(problem) && problem != "" {
			s.logger.Error("the system bus cannot write to its store; it is restarted once the disk takes writes again",
				"problem", problem, "store", s.config.StoreDir)
		}
		since := time.Since(restarted)
		if problem == "" {
			if since > 2*healthRestartMax {
				wait = healthRestartMin
			}
			continue
		}
		if since < wait {
			continue
		}
		if err := probeStore(s.config.StoreDir, healthRoom); err != nil {
			s.logger.Debug("the store of the system bus takes no writes yet", "error", err)
			continue
		}
		if !restarted.IsZero() {
			wait = min(2*wait, healthRestartMax)
		}
		s.logger.Warn("the disk of the system bus takes writes again: restarting the bus, its connections reconnect")
		s.restart(ns)
		restarted = time.Now()
	}
}

// restart replaces the embedded server ns with a new one on the same store,
// unless it was replaced meanwhile. launchServer tries until it runs.
func (s *Server) restart(ns *natsserver.Server) {
	s.routesLock.Lock()
	defer s.routesLock.Unlock()
	if s.ns != ns {
		return
	}
	s.stopServer()
	s.launchServer()
}

// setProblem records what keeps the running server from writing, empty for
// nothing, and reports whether that changed.
func (s *Server) setProblem(problem string) bool {
	s.nsLock.Lock()
	defer s.nsLock.Unlock()
	changed := s.problem != problem
	s.problem = problem
	return changed
}

// storeProblem says which part of the store NATS gave up after a write
// failed, empty for none.
func storeProblem(ns *natsserver.Server) string {
	jsz, err := ns.Jsz(&natsserver.JSzOptions{})
	if err == nil && jsz.Disabled {
		return "JetStream stopped after a write failed"
	}
	// The health lists other states too, such as a replica that is behind:
	// those pass by themselves.
	var failed []string
	for _, e := range ns.Healthz(&natsserver.HealthzOptions{Details: true}).Errors {
		if strings.Contains(e.Error, "write error") {
			failed = append(failed, e.Error)
		}
	}
	return strings.Join(failed, "; ")
}

// probeStore writes a file of size bytes into dir, on the disk, and removes
// it. A file and not the free room of the file system: a quota or a reserve
// refuses writes too. The bytes are random, so that a file system that
// compresses gives them their room.
func probeStore(dir string, size int) (err error) {
	f, err := os.CreateTemp(dir, "norca-probe-")
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, f.Close(), os.Remove(f.Name()))
	}()
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return err
	}
	if _, err := f.Write(buf); err != nil {
		return fmt.Errorf("writing %d bytes: %w", size, err)
	}
	return f.Sync()
}
