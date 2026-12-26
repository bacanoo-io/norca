// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !linux

package boundedproc

// MemoryLimited is whether Limit bounds the memory of a process: on Linux only.
// Elsewhere it bounds the stack, and Watch the heap.
const MemoryLimited = false

// limitMemory does nothing outside Linux.
func limitMemory(int64) error { return nil }
