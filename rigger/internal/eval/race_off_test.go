// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !race

package eval_test

// raceSlowdown widens the time bounds of the tests under the race detector.
const raceSlowdown = 1
