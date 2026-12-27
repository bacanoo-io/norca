// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

// The object store of the bundles of Rigger takes 1GiB of the default
// storage, half of what the other streams leave of a small one, and what
// bus.rigger_bundles_max_bytes says when it is set; the plan of a small
// storage still fits.
func TestConfig_RiggerBundlesBytes(t *testing.T) {
	t.Parallel()

	def := DefaultConfig()
	must.Eq(t, int64(DefaultRiggerBundlesMaxBytes), def.RiggerBundlesBytes())
	must.LessEq(t, def.MaxStorage, def.PlannedStorage())

	small := DefaultConfig()
	small.MaxStorage = 128 << 20
	small.Events.MaxBytes = 16 << 20
	small.ConsulKVMaxBytes = 16 << 20
	must.Eq(t, (small.MaxStorage-small.streamsStorage())/2, small.RiggerBundlesBytes())
	must.Positive(t, small.RiggerBundlesBytes())
	must.LessEq(t, small.MaxStorage, small.PlannedStorage())

	// The other streams take all of it: no object store of the bundles.
	full := DefaultConfig()
	full.MaxStorage = 128 << 20
	full.Events.MaxBytes = 96 << 20
	full.ConsulKVMaxBytes = 16 << 20
	must.Eq(t, 0, full.RiggerBundlesBytes())
	must.LessEq(t, full.MaxStorage, full.PlannedStorage())

	set := DefaultConfig()
	set.RiggerBundlesMaxBytes = 300 << 20
	must.Eq(t, int64(300<<20), set.RiggerBundlesBytes())
}

// JetStream takes no stream whose messages are kept for less than 100ms: a server with
// such an age would run and export nothing.
func TestConfig_EventsMaxAge(t *testing.T) {
	t.Parallel()

	c := DefaultConfig()
	c.Enabled = true
	for _, age := range []time.Duration{0, 100 * time.Millisecond, time.Minute} {
		c.Events.MaxAge = age
		must.NoError(t, c.Validate())
	}
	c.Events.MaxAge = 99 * time.Millisecond
	must.ErrorContains(t, c.Validate(), "bus.events.max_age")
	c.Events.Enabled = false
	must.NoError(t, c.Validate())
}
