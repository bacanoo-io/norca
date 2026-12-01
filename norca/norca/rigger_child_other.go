// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !linux

package norca

// riggerMemoryLimited is whether the process of the evaluations bounds its
// memory: on Linux only. Elsewhere it runs with the time limit (and its
// maximum stack) only (design/rig-integration.md 4.6d, decision 4).
const riggerMemoryLimited = false

// limitRiggerMemory does nothing outside Linux.
func limitRiggerMemory(int64) error { return nil }
