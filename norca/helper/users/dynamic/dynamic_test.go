// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package dynamic

import (
	"errors"
	"testing"

	"github.com/bacanoo-io/norca/norca/helper/users"
	"github.com/shoenig/test/must"
)

func TestStringParse(t *testing.T) {
	name := String(80_042)
	must.Eq(t, "norca:80042", name)

	id, err := Parse(name)
	must.NoError(t, err)
	must.Eq(t, UGID(80_042), id)

	_, err = Parse("nobody")
	must.True(t, errors.Is(err, ErrNotDynamic))

	for _, bad := range []string{"norca:", "norca:x", "norca:-1", "norca:0"} {
		_, err = Parse(bad)
		must.Error(t, err, must.Sprint(bad))
		must.False(t, errors.Is(err, ErrNotDynamic), must.Sprint(bad))
	}
}

func TestLookupUser_dynamic(t *testing.T) {
	uid, gid, home, err := LookupUser("norca:80001")
	must.NoError(t, err)
	must.Eq(t, 80001, uid)
	must.Eq(t, 80001, gid)
	must.Eq(t, Home, home)

	_, _, _, err = LookupUser("norca:nope")
	must.Error(t, err)
}

func TestPoolConfig_Validate(t *testing.T) {
	must.NoError(t, PoolConfig{Min: DefaultMin, Max: DefaultMax}.Validate())
	must.NoError(t, PoolConfig{Min: 5, Max: 5}.Validate())
	must.Error(t, PoolConfig{Min: 0, Max: 5}.Validate())
	must.Error(t, PoolConfig{Min: 6, Max: 5}.Validate())
}

func TestLookup_sharedWithUsersPackage(t *testing.T) {
	// helper/users answers dynamic names too, for the hooks that write
	// files owned by the task user
	u, err := users.Lookup(String(80_007))
	must.NoError(t, err)
	must.Eq(t, "80007", u.Uid)
	must.Eq(t, "80007", u.Gid)
	must.Eq(t, Home, u.HomeDir)

	uid, err := users.UIDforUser(String(80_007))
	must.NoError(t, err)
	must.Eq(t, 80_007, uid)
}
