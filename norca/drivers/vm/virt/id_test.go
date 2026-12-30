// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virt

import (
	"regexp"
	"strings"
	"testing"

	"github.com/shoenig/test/must"
)

const alloc = "8f2c1a9e-5b7d-4c3e-9a10-6d4e2b8f7c55"

func TestNewVMID(t *testing.T) {
	must.Eq(t, "norca-"+alloc+"-vm", string(NewVMID(alloc, "vm")))
	must.Eq(t, NewVMID(alloc, "a b"), NewVMID(alloc, "a b"))

	longest := strings.Repeat("x", 32)
	must.Eq(t, "norca-"+alloc+"-"+longest, string(NewVMID(alloc, longest)))
}

// TestNewVMID_Safe has names that a domain, a file or a socket cannot have.
// No two of them get one ID, and none gets the ID of a name that is kept.
func TestNewVMID_Safe(t *testing.T) {
	names := []string{
		"a b", "a_b", "a/b", "a\\b", "a:b", "a\nb", "á", "é", "a\xffb", "a\xfeb", "", " ", "..", "../x",
		strings.Repeat("x", 32), strings.Repeat("x", 33), strings.Repeat("x", 300),
		strings.Repeat("x", 299) + "y", strings.Repeat("é", 300),
	}
	// A task can have the name that another one gets here.
	for _, name := range names {
		names = append(names, strings.TrimPrefix(string(NewVMID(alloc, name)), "norca-"+alloc+"-"))
	}

	safe := regexp.MustCompile(`^norca-[A-Za-z0-9._-]{1,74}$`)
	seen := map[VMID]string{}
	for _, name := range names {
		id := NewVMID(alloc, name)
		must.RegexMatch(t, safe, string(id))
		if other, ok := seen[id]; ok {
			must.Eq(t, other, name, must.Sprintf("two names have the ID %s", id))
		}
		seen[id] = name
	}
}
