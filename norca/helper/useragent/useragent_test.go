// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package useragent

import (
	"testing"
)

func TestUserAgent(t *testing.T) {
	norcaVersionFunc = func() string { return "0.9.1" }
	rt = "go5.0"

	act := String()

	exp := "Norca/0.9.1 (go5.0)"
	if exp != act {
		t.Errorf("expected %q to be %q", act, exp)
	}
}
