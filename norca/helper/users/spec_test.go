// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package users

import (
	"errors"
	"os/user"
	"runtime"
	"testing"

	"github.com/shoenig/test/must"
)

func TestSplitSpec(t *testing.T) {
	for spec, want := range map[string][2]string{
		"":            {"", ""},
		"web":         {"web", ""},
		"web:":        {"web", ""},
		"web:www":     {"web", "www"},
		":www":        {"", "www"},
		"1000:0":      {"1000", "0"},
		"web:www:oth": {"web", "www"}, // the drivers look at no more
	} {
		name, group := SplitSpec(spec)
		must.Eq(t, want, [2]string{name, group}, must.Sprint(spec))
	}
}

func TestIsRootUser(t *testing.T) {
	for _, name := range []string{"", "root", "0", "00", "+0", "-0"} {
		must.True(t, IsRootUser(name), must.Sprint(name))
	}
	for _, name := range []string{"rooted", "1", "0x0", "nobody", " root"} {
		must.False(t, IsRootUser(name), must.Sprint(name))
	}
}

func TestNeedsGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a user has no such ID there")
	}
	for _, spec := range []string{"1000", "+1000", "1000:", "1000::x"} {
		must.True(t, NeedsGroup(spec), must.Sprint(spec))
	}
	for _, spec := range []string{"", "web", "1000:1000", "1000:0", "web:www", "0", ":1000", "root", "1000x"} {
		must.False(t, NeedsGroup(spec), must.Sprint(spec))
	}
}

func TestInRootGroup(t *testing.T) {
	lookup := func(name string) (*user.User, error) {
		switch name {
		case "web":
			return &user.User{Uid: "1000", Gid: "1000"}, nil
		case "operator":
			return &user.User{Uid: "11", Gid: "0"}, nil
		case "admin":
			return &user.User{Uid: "1001", Gid: "1001"}, nil
		case "broken":
			return &user.User{Uid: "1002", Gid: "1002"}, nil
		}
		return nil, user.UnknownUserError(name)
	}
	byID := func(id string) (*user.User, error) {
		switch id {
		case "1000":
			return lookup("web")
		case "1003":
			return nil, errors.New("no answer")
		}
		return nil, user.UnknownUserIdError(1001)
	}
	groups := func(u *user.User) ([]string, error) {
		switch u.Uid {
		case "1001":
			return []string{"1001", "27", "0"}, nil
		case "1002":
			return nil, errors.New("no answer")
		}
		return []string{u.Gid}, nil
	}
	unavailable := errors.New("no answer")
	for name, want := range map[string]struct {
		in  bool
		err error
	}{
		"web": {}, "1000": {}, "+1000": {}, "operator": {in: true}, "admin": {in: true},
		"other": {err: ErrUnknown}, "1001": {err: ErrUnknown}, "": {err: ErrUnknown},
		"broken": {err: unavailable}, "1003": {err: unavailable},
	} {
		in, err := inRootGroup(name, lookup, byID, groups)
		must.Eq(t, want.in, in, must.Sprint(name))
		if want.err == nil {
			must.NoError(t, err, must.Sprint(name))
		} else {
			must.EqError(t, err, want.err.Error(), must.Sprint(name))
		}
	}

	if runtime.GOOS == "windows" {
		return // a user has no such ID there
	}
	// This node
	_, err := InRootGroup("123456")
	must.ErrorIs(t, err, ErrUnknown)
	if nobody, err := user.Lookup("nobody"); err == nil {
		for _, name := range []string{"nobody", nobody.Uid} {
			in, err := InRootGroup(name)
			must.NoError(t, err, must.Sprint(name))
			must.False(t, in, must.Sprint(name))
		}
	}
}

func TestIsRootGroup(t *testing.T) {
	lookup := func(name string) (*user.Group, error) {
		switch name {
		case "wheel":
			return &user.Group{Name: name, Gid: "0"}, nil
		case "www", "0x0":
			return &user.Group{Name: name, Gid: "33"}, nil
		}
		return nil, user.UnknownGroupError(name)
	}
	for _, group := range []string{"root", "0", "00", "+0", "-0", "wheel"} {
		must.True(t, isRootGroup(group, lookup), must.Sprint(group))
	}
	for _, group := range []string{"", "www", "33", "0x0", "nobody-knows", "root "} {
		must.False(t, isRootGroup(group, lookup), must.Sprint(group))
	}
	must.True(t, IsRootGroup("0"))
	must.False(t, IsRootGroup("no-such-group"))
}
