// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package consulkv

import (
	"strings"
	"testing"

	"github.com/shoenig/test/must"
)

// A key is a part of the subject of a request, and NATS closes the connection
// of a client whose subject is too long, for good. So a key that is too long
// is refused before it is sent, and the connection stays.
func TestKeyTooLong(t *testing.T) {
	ctx := t.Context()
	kv := testBucket(t)
	const scope = "default.consul=2Fkv."

	calls := map[string]func(key string) error{
		"Get":        func(k string) error { _, _, err := Get(ctx, kv, scope, k, false, 0, 0); return err },
		"Get prefix": func(k string) error { _, _, err := Get(ctx, kv, scope, k+"/", true, 0, 0); return err },
		"Put":        func(k string) error { _, err := Put(ctx, kv, scope, k, []byte("v"), nil); return err },
		"Delete":     func(k string) error { _, _, err := Delete(ctx, kv, scope, k, nil); return err },
	}
	longest := maxKeyLen(kv) - len(scope)
	must.Greater(t, 3500, longest)
	for name, call := range calls {
		// The longest one is taken by every request that the client makes.
		must.NoError(t, call(strings.Repeat("k", longest-2)), must.Sprint(name))

		for _, key := range []string{
			strings.Repeat("k", longest+1),
			strings.Repeat("\xff", longest/3+1), // three bytes each
			strings.Repeat("k", 1<<20),
		} {
			must.ErrorIs(t, call(key), ErrKeyTooLong, must.Sprint(name))
		}
		must.NoError(t, call("app/db"), must.Sprint(name))
	}

	_, err := NATSKey(kv, strings.Repeat("p", longest)+".", "app/a-key-of-more-than-the-rest")
	must.ErrorIs(t, err, ErrKeyTooLong, must.Sprint("the scope counts"))
	k, err := NATSKey(kv, scope, "app/db.url")
	must.NoError(t, err)
	must.Eq(t, scope+"app.db=2Eurl", k)
}
