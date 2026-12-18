// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !linux

package executor

// resetOOMScoreAdj does nothing: OOM score adjustments are Linux only.
func resetOOMScoreAdj(int) error { return nil }
