// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build release

package vm

import "context"

// waitAt is only for tests of the whole agent.
func waitAt(context.Context, string) error { return nil }
