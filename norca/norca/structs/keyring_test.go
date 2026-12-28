// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestNewRootKey(t *testing.T) {
	ci.Parallel(t)

	key, err := NewRootKey(EncryptionAlgorithmAES256GCM)
	must.NoError(t, err)
	must.NoError(t, key.Validate())

	_, err = NewRootKey("aes128-gcm")
	must.EqError(t, err, `unknown root key algorithm "aes128-gcm"`)
}

func TestRootKey_Validate(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name   string
		change func(*RootKey)
		err    string
	}{
		{"no metadata", func(k *RootKey) { k.Meta = nil }, "root key metadata is required"},
		{"unknown algorithm", func(k *RootKey) { k.Meta.Algorithm = "aes128-gcm" }, `unknown root key algorithm "aes128-gcm"`},
		{"no material", func(k *RootKey) { k.Key = nil }, "root key material is required"},
		{"16 bytes", func(k *RootKey) { k.Key = k.Key[:16] }, "root key material of aes256-gcm must have 32 bytes, not 16"},
		{"33 bytes", func(k *RootKey) { k.Key = append(k.Key, 1) }, "root key material of aes256-gcm must have 32 bytes, not 33"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, err := NewRootKey(EncryptionAlgorithmAES256GCM)
			must.NoError(t, err)
			tc.change(key)
			must.EqError(t, key.Validate(), tc.err)
		})
	}
	must.EqError(t, (*RootKey)(nil).Validate(), "root key is required")
}
