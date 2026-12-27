// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package executor

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/opencontainers/cgroups"
	"github.com/shoenig/test/must"
)

func TestEnvValue(t *testing.T) {
	ci.Parallel(t)

	env := []string{"NORCA_TASK_NAME_X=x", "NORCA_TASK_NAME=NORCA=API", "EMPTY=", "NORCA_TASK_NAME=second"}
	must.Eq(t, "NORCA=API", envValue(env, "NORCA_TASK_NAME"))
	must.Eq(t, "", envValue(env, "EMPTY"))
	must.Eq(t, "", envValue(env, "NORCA_TASK"))

	// Every letter of these names is one of the variable, too.
	for _, name := range []string{"API", "STORE", "_", "TASK_NAME"} {
		must.Eq(t, name, envValue([]string{"NORCA_TASK_NAME=" + name}, "NORCA_TASK_NAME"))
	}
}

func TestDisableSwap(t *testing.T) {
	ci.Parallel(t)

	r := &cgroups.Resources{Memory: 48 << 20, MemoryReservation: 32 << 20}
	disableSwap(r, true)
	swap, err := cgroups.ConvertMemorySwapToCgroupV2Value(r.MemorySwap, r.Memory)
	must.NoError(t, err)
	must.Eq(t, 0, swap)
	// The library takes a zero here for "not set", and sets no limit.
	must.Positive(t, r.MemorySwap)

	// Without swap accounting, v1 refuses the limit for memory and swap.
	r = &cgroups.Resources{Memory: 48 << 20}
	disableSwap(r, false)
	must.Zero(t, r.MemorySwap)
}
