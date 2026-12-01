// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"slices"
	"strings"
	"testing"
)

// The process of the evaluations is a command for the servers only: it is
// hidden from the help, and norca runs it.
func TestRun_RiggerEvaluateHidden(t *testing.T) {
	setCompLine(t, "")

	if !slices.Contains(hidden, "rigger-evaluate") {
		t.Errorf("rigger-evaluate is not hidden: %q", hidden)
	}

	out := captureStdout(t, func() { Run([]string{"--help"}) })
	if strings.Contains(out, "rigger-evaluate") {
		t.Errorf("the help shows rigger-evaluate:\n%s", out)
	}

	// Without its memory it refuses to start; that it ran at all shows it
	// is a command of norca (an unknown one is the help, exit code 127).
	if code := Run([]string{"rigger-evaluate"}); code != 1 {
		t.Errorf("Run(rigger-evaluate) = %d, want 1", code)
	}
}
