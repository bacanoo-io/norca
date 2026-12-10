// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"testing"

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

// The account FEDERATION has its own share of the storage plan, only when the
// agent has the federation block.
func TestConfig_FederationBudget(t *testing.T) {
	t.Parallel()

	must.Eq(t, int64(1<<30), DefaultConfig().FederationMaxBytes)
	must.Eq(t, "", DefaultConfig().JetStreamDomain)

	t.Run("planned storage", func(t *testing.T) {
		t.Parallel()

		off := DefaultConfig()
		on := DefaultConfig()
		on.Federation = true
		on.FederationMaxBytes = 256 << 20

		must.Eq(t, int64(0), off.FederationBytes())
		must.Eq(t, int64(256<<20), on.FederationBytes())
		must.Eq(t, off.PlannedStorage()+(256<<20)-(off.RiggerBundlesBytes()-on.RiggerBundlesBytes()), on.PlannedStorage())
	})

	t.Run("default bundles shrink by the federation share", func(t *testing.T) {
		t.Parallel()

		off := DefaultConfig()
		off.Enabled = true
		off.MaxStorage = 2 << 30
		off.Events.MaxBytes = 512 << 20
		on := off.Copy()
		on.Federation = true
		on.FederationMaxBytes = 256 << 20

		must.Eq(t, int64(128<<20), off.RiggerBundlesBytes()-on.RiggerBundlesBytes())
		must.NoError(t, off.Validate())
		must.NoError(t, on.Validate())
		must.LessEq(t, on.MaxStorage, on.PlannedStorage())
	})

	t.Run("over budget is refused", func(t *testing.T) {
		t.Parallel()

		c := DefaultConfig()
		c.Enabled = true
		c.MaxStorage = 2 << 30
		c.Events.MaxBytes = 1 << 30
		c.FederationMaxBytes = 1 << 30

		// The same config passes without the block.
		must.NoError(t, c.Validate())

		c.Federation = true
		must.ErrorContains(t, c.Validate(), "bus.federation_max_bytes")
	})

	t.Run("zero limit is refused", func(t *testing.T) {
		t.Parallel()

		c := DefaultConfig()
		c.Enabled = true
		c.Federation = true
		c.FederationMaxBytes = 0
		must.ErrorContains(t, c.Validate(), "bus.federation_max_bytes")

		c.Federation = false
		must.NoError(t, c.Validate())
	})
}
