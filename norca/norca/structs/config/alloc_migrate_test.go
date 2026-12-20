// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package config

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/shoenig/test/must"
)

func TestAllocMigrateConfig_MergeFieldByField(t *testing.T) {
	ci.Parallel(t)

	a := &AllocMigrateConfig{Mode: pointer.Of("direct"), Port: pointer.Of(4700)}
	b := &AllocMigrateConfig{Port: pointer.Of(4800)}

	got := a.Merge(b)
	must.Eq(t, "direct", *got.Mode)
	must.Eq(t, 4800, *got.Port)

	got = a.Merge(&AllocMigrateConfig{Mode: pointer.Of("relay")})
	must.Eq(t, "relay", *got.Mode)
	must.Eq(t, 4700, *got.Port)

	must.Nil(t, (*AllocMigrateConfig)(nil).Merge(nil))
	must.Eq(t, "direct", *(*AllocMigrateConfig)(nil).Merge(a).Mode)
	must.Eq(t, "direct", *a.Merge(nil).Mode)

	// the merge does not alias its inputs
	got = a.Merge(nil)
	*got.Mode = "relay"
	must.Eq(t, "direct", *a.Mode)
}

func TestAllocMigrateConfig_Validate(t *testing.T) {
	ci.Parallel(t)

	must.NoError(t, (*AllocMigrateConfig)(nil).Validate())
	must.NoError(t, (&AllocMigrateConfig{}).Validate())
	for _, m := range []string{"auto", "direct", "relay"} {
		must.NoError(t, (&AllocMigrateConfig{Mode: pointer.Of(m), Port: pointer.Of(4651)}).Validate())
	}

	err := (&AllocMigrateConfig{Mode: pointer.Of("fast")}).Validate()
	must.ErrorContains(t, err, `"fast"`)
	must.ErrorContains(t, err, "auto")
	must.ErrorContains(t, err, "direct")
	must.ErrorContains(t, err, "relay")

	for _, p := range []int{0, -1, 65536, 70000} {
		err := (&AllocMigrateConfig{Port: pointer.Of(p)}).Validate()
		must.ErrorContains(t, err, "port", must.Sprintf("port %d", p))
	}
	must.NoError(t, (&AllocMigrateConfig{Port: pointer.Of(65535)}).Validate())
	must.NoError(t, (&AllocMigrateConfig{Port: pointer.Of(1)}).Validate())
}
