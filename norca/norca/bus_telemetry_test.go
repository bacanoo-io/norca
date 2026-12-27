// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// The clock of the server that stores the messages may be ahead of ours.
func TestPublishedTime(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	must.Eq(t, now, publishedTime(now.Add(time.Hour), now))
	must.Eq(t, now.Add(-time.Hour), publishedTime(now.Add(-time.Hour), now)) // an old message
}
