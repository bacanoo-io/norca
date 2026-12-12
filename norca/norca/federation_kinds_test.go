// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"slices"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"
)

// TestFederationObjectKinds_Classified checks that the two lists of the
// federation, the configuration kinds and the record kinds, name every
// built-in object kind of the servers, by group and name, exactly once and
// nothing else. A new built-in kind fails this test until it is put on one
// of the lists.
func TestFederationObjectKinds_Classified(t *testing.T) {
	t.Parallel()

	var builtin []string

	for _, kinds := range [][]*structs.ObjectKind{
		builtinReleaseKinds(),
		builtinNodeScalingKinds(),
		builtinCertificateKinds(),
		builtinSnapshotKinds(),
		builtinVolumeRequestKinds(),
		builtinTenantKinds(),
		builtinRiggerRegistryKinds(),
		builtinRiggerOperationKinds(),
	} {
		for _, k := range kinds {
			builtin = append(builtin, k.KindRef())
		}
	}

	configuration, records := norcaapi.FederationObjectKinds()
	listed := slices.Concat(configuration, records)

	for _, k := range builtin {
		n := 0
		for _, l := range listed {
			if l == k {
				n++
			}
		}

		must.Eq(t, 1, n, must.Sprintf("built-in kind %q is on the federation lists %d times, want once", k, n))
	}

	for _, l := range listed {
		must.True(t, slices.Contains(builtin, l), must.Sprintf("%q is on a federation list but is not a built-in kind", l))
	}
}
