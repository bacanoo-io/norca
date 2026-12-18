// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestOperatorRootKeyringRemove_matchRootKeyID(t *testing.T) {
	ci.Parallel(t)

	keys := []*api.RootKeyMeta{
		{KeyID: "a1b2c3d4-0000-0000-0000-000000000001"},
		{KeyID: "a1b2c3d4-0000-0000-0000-000000000002"},
		{KeyID: "f0e1d2c3-0000-0000-0000-000000000003"},
	}

	id, err := matchRootKeyID(keys, "f0e1d2c3")
	must.NoError(t, err)
	must.Eq(t, "f0e1d2c3-0000-0000-0000-000000000003", id)

	id, err = matchRootKeyID(keys, "a1b2c3d4-0000-0000-0000-000000000002")
	must.NoError(t, err)
	must.Eq(t, "a1b2c3d4-0000-0000-0000-000000000002", id)

	_, err = matchRootKeyID(keys, "a1b2c3d4")
	must.ErrorContains(t, err, "matches several keys")

	_, err = matchRootKeyID(keys, "ffff")
	must.ErrorContains(t, err, "no key with ID or prefix")
}
