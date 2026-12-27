// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package users

import (
	"os/user"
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
