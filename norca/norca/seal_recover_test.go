// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/seal"
	"github.com/shoenig/test/must"
)

// Old shares recover the key also if some that were entered before belong to
// another key: nobody can see that on a share.
func TestSealRecovery_WrongShares(t *testing.T) {
	ci.Parallel(t)
	info, key, shares, err := seal.Generate(5, 3)
	must.NoError(t, err)
	s := seal.NewShares()
	must.NoError(t, s.SetKey(info, key))
	coreKey, err := seal.RandomKey()
	must.NoError(t, err)
	raw, err := seal.WrapCoreKey(context.Background(), []seal.Seal{s}, coreKey)
	must.NoError(t, err)
	env, err := seal.ParseCoreEnvelope(raw)
	must.NoError(t, err)
	_, _, other, err := seal.Generate(5, 3)
	must.NoError(t, err)

	for _, tc := range []struct {
		name    string
		entered [][]byte
	}{
		{"none", [][]byte{shares[0], shares[1], shares[2]}},
		{"first", [][]byte{other[4], shares[0], shares[1], shares[2]}},
		{"between", [][]byte{shares[0], other[4], shares[1], shares[3]}},
		{"with the number of a right one", [][]byte{other[0], shares[0], shares[1], shares[2]}},
		{"two", [][]byte{other[0], shares[4], other[3], shares[1], shares[2]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &sealManager{}
			for i, share := range tc.entered {
				got, progress := m.addRecoveryShare(env, share)
				if i < len(tc.entered)-1 {
					must.Nil(t, got)
					must.Eq(t, i+1, progress)
					continue
				}
				must.Eq(t, coreKey, got)
				must.Eq(t, 0, progress)
			}
		})
	}

	// The work has a limit for any number of shares.
	m := &sealManager{}
	for range maxRecoveryShares {
		wrong, err := seal.RandomKey()
		must.NoError(t, err)
		m.recovery = append(m.recovery, append(wrong, byte(len(m.recovery)+1)))
	}
	got, progress := m.addRecoveryShare(env, m.recovery[0])
	must.Nil(t, got)
	must.Eq(t, maxRecoveryShares, progress)
}
