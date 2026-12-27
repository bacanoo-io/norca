// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build race

package admission

// raceDetector reports whether the tests run with the race detector, under
// which an evaluation is several times slower: the limit for the time ends it
// before the limit for the work can.
const raceDetector = true
