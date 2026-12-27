// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"context"
	"io"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// An object that the record names and that is gone from the store is an error, so that a
// restore stops before it changes anything. Only a backup that was taken without it has none.
func TestReadObjects_Missing(t *testing.T) {
	ci.Parallel(t)
	const bucket = "bucket-primary"
	restore := func(archive io.Reader) (*state.StateStore, error) {
		_, err := io.Copy(io.Discard, archive)
		return state.TestStateStore(t), err
	}
	for _, tc := range []struct{ name, key string }{
		{structs.BackupObjectKeyring, KeyringKey},
		{structs.BackupObjectSecretStoreKey, SecretStoreKeyKey},
		{structs.BackupObjectConsulKV, ConsulKVKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			env := newTestEnv(t, 1024)
			env.deps.SecretStoreKey = func() ([]byte, error) { return []byte("0123456789abcdef0123456789abcdef"), nil }
			env.deps.ConsulKV = func(context.Context) ([]byte, error) { return consulkv.Encode(&consulkv.Export{}) }
			m := lead(t, New(env.config("primary"), env.deps))
			record, err := m.Save(SaveOptions{})
			must.NoError(t, err)
			dest, st, err := m.ReadDestination(record, "")
			must.NoError(t, err)
			ids := env.identities(t)

			read := func() error {
				_, err := ReadKeys(t.Context(), dest, record, st, ids)
				if err == nil {
					_, err = ReadSecretStoreKey(t.Context(), dest, record, st, ids)
				}
				if err == nil {
					_, err = ReadConsulKV(t.Context(), dest, record, st, ids)
				}
				return err
			}
			must.NoError(t, read())

			full := "norca/eu/" + record.Path + "/" + tc.key
			must.NotNil(t, env.s3.Object(bucket, full))
			must.NoError(t, dest.DeletePrefix(t.Context(), record.Path+"/"+tc.key))
			must.ErrorIs(t, read(), ErrNotFound)
			must.ErrorContains(t, read(), tc.name)
			_, err = m.Load(t.Context(), record, "", env.identity.String(), restore)
			must.ErrorIs(t, err, ErrNotFound)

			delete(st.Objects, tc.name) // taken without it
			must.NoError(t, read())
			_, err = m.Load(t.Context(), record, "", env.identity.String(), restore)
			must.NoError(t, err)
		})
	}
}
