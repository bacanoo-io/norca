// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package boundedproc bounds a child process that does work which may not take
// more than its share: a server evaluates the modules of Rigger and parses job
// files in one. A stack overflow or a failed allocation ends a Go program, and
// nothing can recover from it; in a child process it ends the child only.
package boundedproc

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"strings"
	"sync"
	"time"
)

// The causes of the end of a process that took too much.
var (
	ErrMemory = errors.New("out of memory")
	ErrStack  = errors.New("a stack overflow")
)

// The bounds of the maximum stack.
const (
	stackMin = 8 << 20
	stackMax = 256 << 20
)

// MaxStack is the maximum stack of a process of memory bytes: an eighth of it,
// at least 8 MiB and at most 256 MiB. Growing a stack copies it, so a stack
// takes up to one and a half times its size.
func MaxStack(memory int64) int {
	return int(min(max(memory/8, stackMin), stackMax))
}

// Limit bounds this process to memory bytes: its maximum stack, and on Linux
// its address space and the soft limit of its heap (limitMemory).
func Limit(memory int64) error {
	debug.SetMaxStack(MaxStack(memory))

	return limitMemory(memory)
}

// watchInterval is how often Watch looks at the heap.
const watchInterval = 5 * time.Millisecond

// Watch ends this process, as one that is out of memory, when its heap has more
// than memory bytes. It is for the systems where Limit can't bound the memory:
// the process may take more for a moment.
func Watch(memory int64) {
	go func() {
		sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}

		for range time.Tick(watchInterval) {
			metrics.Read(sample)

			if sample[0].Value.Uint64() > uint64(memory) { //nolint:gosec // G115: memory is positive
				fmt.Fprintln(os.Stderr, "fatal error: out of memory")
				os.Exit(2)
			}
		}
	}()
}

// Cause names why a process ended, from what it wrote on its error stream: the
// Go runtime says "fatal error: stack overflow" for a stack past its maximum,
// and "out of memory" or "cannot allocate memory" for an allocation past the
// address space; a thread it can't make is out of memory too, and so is the
// shadow memory of a binary built with -race that the address space does not
// hold. The kind is ErrStack, ErrMemory or nil; the detail is the fatal error,
// or else the first line that is not empty.
func Cause(stderr string) (kind error, detail string) {
	lines := strings.Split(stderr, "\n")

	fatal := ""
	if i := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "fatal error: ") }); i >= 0 {
		fatal = strings.TrimSpace(lines[i])
	}

	detail = cmp.Or(fatal, firstLine(lines))

	if strings.Contains(stderr, "goroutine stack exceeds") || fatal == "fatal error: stack overflow" {
		return ErrStack, detail
	}

	for _, s := range []string{
		"out of memory", "cannot allocate memory", "failed to create new OS thread", "pthread_create failed",
		"too many address space collisions for -race mode",
	} {
		if strings.Contains(stderr, s) {
			return ErrMemory, detail
		}
	}

	return nil, detail
}

// firstLine is the first line of lines that is not empty.
func firstLine(lines []string) string {
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" {
			return l
		}
	}

	return ""
}

// stderrHead is what a Stderr keeps.
const stderrHead = 64 << 10

// Stderr keeps the beginning of the error stream of a process, where the Go
// runtime says why it ended before the stacks of its goroutines, and drops the
// rest.
type Stderr struct {
	mu  sync.Mutex
	buf []byte
}

func (b *Stderr) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if room := stderrHead - len(b.buf); room > 0 {
		b.buf = append(b.buf, p[:min(room, len(p))]...)
	}

	return len(p), nil
}

func (b *Stderr) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return string(b.buf)
}
