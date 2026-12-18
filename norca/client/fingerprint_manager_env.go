// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"time"

	"github.com/bacanoo-io/norca/norca/client/fingerprint"
	"github.com/bacanoo-io/norca/norca/helper"
)

// envRetrySchedule bounds the retries of an environment (cloud)
// fingerprinter: attempts tries, the first after base, each further one
// after twice the previous wait, no wait longer than limit.
type envRetrySchedule struct {
	base     time.Duration
	limit    time.Duration
	attempts int
}

// defaultEnvRetrySchedule tries again after 2, 4, 8, 16, 30 and 30 seconds,
// about 90 seconds in all: long enough for the network and the metadata
// service of a cloud instance that is still booting, short enough that a
// node outside every cloud stops asking soon. The fingerprinters keep their
// own request timeout (2 s).
var defaultEnvRetrySchedule = envRetrySchedule{
	base:     2 * time.Second,
	limit:    30 * time.Second,
	attempts: 6,
}

// wait returns the delay before retry number attempt, counting from zero.
func (s envRetrySchedule) wait(attempt int) time.Duration {
	return helper.Backoff(s.base, s.limit, uint64(attempt))
}

// retryEnvFingerprint runs an environment fingerprinter again in the
// background until it detects its environment, its retries run out or the
// client shuts down. A detection updates the node like any fingerprint, so
// the node is registered again with the cloud attributes.
func (fm *FingerprintManager) retryEnvFingerprint(f fingerprint.Fingerprint, name string) {
	sched := fm.envRetry
	timer := time.NewTimer(0)
	defer timer.Stop()

	for attempt := 0; attempt < sched.attempts; attempt++ {
		timer.Reset(sched.wait(attempt))
		select {
		case <-timer.C:
		case <-fm.shutdownCh:
			return
		}

		detected, err := fm.fingerprint(name, f)
		switch {
		case err != nil:
			fm.logger.Debug("environment fingerprint failed", "fingerprinter", name,
				"attempt", attempt+1, "attempts", sched.attempts, "error", err)
		case detected:
			fm.logger.Info("environment detected after retry", "fingerprinter", name, "attempt", attempt+1)
			return
		}
	}
	fm.logger.Debug("environment not detected, retries done", "fingerprinter", name)
}
