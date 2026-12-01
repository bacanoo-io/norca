// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package norca

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime/debug"
	"strconv"
	"syscall"
)

// riggerMemoryLimited is whether the process of the evaluations bounds its
// memory: on Linux.
const riggerMemoryLimited = true

// limitRiggerMemory bounds the memory of this process, a process of the
// evaluations: RLIMIT_AS is the address space it has now plus memory, and
// GOMEMLIMIT is memory. RLIMIT_AS counts what a process reserves, not what
// it uses, and a Go program reserves much more than it uses when it starts
// (the arenas of the heap, the stacks of its threads): the norca binary has
// about 2 GiB of address space before its first request. So the limit is
// what may be added to that. An allocation past it fails, and the Go
// runtime ends the process with "fatal error: out of memory".
func limitRiggerMemory(memory int64) error {
	base, err := riggerAddressSpace()
	if err != nil {
		return err
	}

	limit := base + uint64(memory) //nolint:gosec // G115: memory is positive
	if limit < base {
		limit = math.MaxUint64
	}

	if err := syscall.Setrlimit(syscall.RLIMIT_AS, &syscall.Rlimit{Cur: limit, Max: limit}); err != nil {
		return fmt.Errorf("setting RLIMIT_AS to %d bytes: %w", limit, err)
	}

	debug.SetMemoryLimit(memory)

	return nil
}

// riggerAddressSpace is the address space of this process in bytes: VmSize
// of /proc/self/status.
func riggerAddressSpace() (uint64, error) {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, err
	}

	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		rest, ok := bytes.CutPrefix(sc.Bytes(), []byte("VmSize:"))
		if !ok {
			continue
		}

		kb, err := strconv.ParseUint(string(bytes.TrimSuffix(bytes.TrimSpace(rest), []byte(" kB"))), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("reading VmSize of /proc/self/status: %w", err)
		}

		return kb << 10, nil
	}

	return 0, errors.New("no VmSize in /proc/self/status")
}
