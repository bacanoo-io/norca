// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// TestMain runs the test binary as the process of the evaluations of a
// server when a server of a test starts one (os.Executable is the test
// binary), and as a child of the tests below when they start one.
func TestMain(m *testing.M) {
	if code, ok := RiggerEvaluationChild(os.Args[1:]); ok {
		os.Exit(code)
	}

	if code, ok := testRiggerChild(os.Args[1:]); ok {
		os.Exit(code)
	}

	os.Exit(m.Run())
}

// testRiggerChildArg starts the test binary as a child of the tests, which
// does what the word after it says.
const testRiggerChildArg = "rigger-child-test"

// testRiggerChild is a child of the tests of the process of the
// evaluations, of the memory after the mode (the limits of a process of the
// evaluations): it reads a request and then answers it (echo), never answers
// (hang), recurses without end (stack), allocates without end (alloc),
// reports its limits and waits for the end of its requests (limits), ends
// with an error of its own (exit), or ends without an answer (quit).
func testRiggerChild(args []string) (int, bool) {
	i := slices.Index(args, testRiggerChildArg)
	if i < 0 || i+2 >= len(args) {
		return 0, false
	}

	mode := args[i+1]

	memory, err := strconv.ParseInt(args[i+2], 10, 64)
	if err != nil {
		return 7, true
	}

	if mode == "echo" {
		_, _ = io.Copy(os.Stdout, os.Stdin)

		return 0, true
	}

	var request [1]byte
	if _, err := io.ReadFull(os.Stdin, request[:]); err != nil {
		return 4, true
	}

	// The address space before the limits.
	before := testAddressSpace()
	if err := limitRiggerChild(memory); err != nil {
		return 5, true
	}

	switch mode {
	case "hang":
		time.Sleep(time.Hour)
	case "stack":
		fmt.Println(recurse(0))
	case "alloc":
		var keep [][]byte
		for {
			b := make([]byte, 16<<20)
			for j := range b {
				b[j] = 1
			}

			keep = append(keep, b)
		}
	case "limits":
		fmt.Printf("limits %d %d %d\n", debug.SetMemoryLimit(-1), debug.SetMaxStack(1<<30), before)

		_, _ = io.Copy(io.Discard, os.Stdin)

		return 0, true
	case "exit":
		fmt.Fprintln(os.Stderr, "something broke\nand more")

		return 3, true
	case "quit":
		return 0, true
	}

	return 6, true
}

// testAddressSpace is the address space of this process in bytes, from
// /proc/self/status (Linux); 0 elsewhere.
func testAddressSpace() int64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}

	for line := range strings.Lines(string(data)) {
		if rest, ok := strings.CutPrefix(line, "VmSize:"); ok {
			kb, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)

			return kb << 10
		}
	}

	return 0
}

// recurse calls itself without end.
func recurse(n int) int {
	var pad [64]byte

	pad[n%len(pad)] = byte(n)

	return recurse(n+1) + int(pad[0])
}

// startTestRiggerChild starts the test binary as a child of the tests.
func startTestRiggerChild(t *testing.T, mode string, limits RiggerProcessLimits) *riggerChild {
	t.Helper()

	exe, err := os.Executable()
	must.NoError(t, err)

	c, err := startRiggerChild(exe, []string{testRiggerChildArg, mode, strconv.FormatInt(limits.Memory, 10)}, limits)
	must.NoError(t, err)

	t.Cleanup(func() {
		_ = c.Close()
		_ = c.Wait()
	})

	return c
}

// The process of the evaluations is the binary of the server run again as
// its hidden command, with the memory it may take; a test binary runs no
// tests when it is started so, unless its TestMain serves (TestMain above).
func TestRiggerChildArgs(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, []string{"rigger-evaluate", "-memory", "1073741824"}, riggerChildArgs("/usr/bin/norca", 1<<30))
	must.Eq(t, []string{"rigger-evaluate", "-memory", "5"}, riggerChildArgs(`C:\norca\norca.exe`, 5))
	must.Eq(t, []string{"-test.run=^$", "rigger-evaluate", "-memory", "5"}, riggerChildArgs("/tmp/go-build1/norca.test", 5))
	must.Eq(t, []string{"-test.run=^$", "rigger-evaluate", "-memory", "5"}, riggerChildArgs(`C:\Temp\agent.test.exe`, 5))
}

// The limits of the process: those of the configuration, and the defaults
// (1 GiB, 60 s) for those that are not positive.
func TestRiggerProcessDefaults(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, RiggerProcessLimits{Memory: 1 << 30, Time: time.Minute}, riggerProcessDefaults(RiggerProcessLimits{}))
	must.Eq(t, RiggerProcessLimits{Memory: 1 << 30, Time: time.Minute}, riggerProcessDefaults(RiggerProcessLimits{Memory: -1, Time: -time.Second}))
	must.Eq(t, RiggerProcessLimits{Memory: 64 << 20, Time: 5 * time.Second}, riggerProcessDefaults(RiggerProcessLimits{Memory: 64 << 20, Time: 5 * time.Second}))
}

// The maximum stack of the process is an eighth of its memory, at least 8
// MiB and at most 256 MiB.
func TestRiggerChildStack(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, 128<<20, riggerChildStack(1<<30))
	must.Eq(t, 8<<20, riggerChildStack(1<<20))
	must.Eq(t, 256<<20, riggerChildStack(8<<30))
}

// The hidden command refuses a command line without a positive memory
// before it sets a limit of the process: these run in the test process.
func TestRunRiggerEvaluations_Arguments(t *testing.T) {
	ci.Parallel(t)

	tests := []struct {
		name     string
		args     []string
		expected string
	}{
		{name: "no memory", args: nil, expected: "-memory must be a positive number of bytes"},
		{name: "a negative memory", args: []string{"-memory", "-5"}, expected: "-memory must be a positive number of bytes"},
		{name: "a memory that is not a number", args: []string{"-memory", "1GiB"}, expected: "invalid value"},
		{name: "an unknown flag", args: []string{"-memory", "5", "-time", "1s"}, expected: "flag provided but not defined: -time"},
		{name: "an argument", args: []string{"-memory", "5", "stack.hcl"}, expected: "takes no arguments, not stack.hcl"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer

			code := RunRiggerEvaluations(t.Context(), tt.args, strings.NewReader(""), &stdout, &stderr)
			must.Eq(t, 1, code)
			must.StrContains(t, stderr.String(), tt.expected)
			must.Eq(t, "", stdout.String())
		})
	}
}

// The cause of a process that ended, from what it wrote on its error
// stream: a stack overflow, out of memory (the address space, a thread),
// or what it said.
func TestRiggerChildCause(t *testing.T) {
	ci.Parallel(t)

	exit := errors.New("exit status 2")
	limits := RiggerProcessLimits{Memory: 1 << 30, Time: time.Minute}

	tests := []struct {
		name     string
		stderr   string
		is       error
		expected string
	}{
		{
			name:     "a stack overflow",
			stderr:   "runtime: goroutine stack exceeds 134217728-byte limit\nruntime: sp=0xc020160398 stack=[0xc020160000, 0xc040160000]\nfatal error: stack overflow\n\nruntime stack:\n...",
			is:       errRiggerChildStack,
			expected: "a stack overflow: the evaluation went deeper than a stack of 128 MiB",
		},
		{
			name:     "a block the address space does not hold",
			stderr:   "runtime: out of memory: cannot allocate 1073741824-byte block (5357568 in use)\nfatal error: out of memory\n\ngoroutine 1 [running]:\n...",
			is:       errRiggerChildMemory,
			expected: "out of memory",
		},
		{
			name:   "a mapping the address space does not hold",
			stderr: "runtime: mmap(0xc000400000, 67108864) returned 0, cannot allocate memory\nfatal error: runtime: cannot allocate memory\n",
			is:     errRiggerChildMemory,
		},
		{
			name:   "a thread",
			stderr: "runtime: failed to create new OS thread (have 7 already; errno=12)\nruntime: may need to increase max user processes (ulimit -u)\nfatal error: newosproc\n",
			is:     errRiggerChildMemory,
		},
		{
			name:   "a thread of cgo",
			stderr: "runtime/cgo: pthread_create failed: Resource temporarily unavailable\nSIGABRT: abort\n",
			is:     errRiggerChildMemory,
		},
		{
			name:   "the shadow memory of the race detector",
			stderr: "fatal error: too many address space collisions for -race mode\n",
			is:     errRiggerChildMemory,
		},
		{
			name:     "an error of its own",
			stderr:   "reading a request: unexpected EOF\n",
			expected: "it ended with exit status 2: reading a request: unexpected EOF",
		},
		{
			name:     "a fatal error after other lines",
			stderr:   "a line\nfatal error: concurrent map writes\n\ngoroutine 7 [running]:\n",
			expected: "it ended with exit status 2: fatal error: concurrent map writes",
		},
		{
			name:     "nothing said",
			expected: "it ended with exit status 2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := riggerChildCause(tt.stderr, exit, limits)
			must.Error(t, err)

			if tt.is != nil {
				must.ErrorIs(t, err, tt.is)
			}

			if tt.expected != "" {
				must.StrContains(t, err.Error(), tt.expected)
			}
		})
	}

	// Out of memory names the setting where it is the limit, on Linux.
	err := riggerChildCause("fatal error: out of memory\n", exit, limits)
	if runtime.GOOS == "linux" {
		must.StrContains(t, err.Error(), "out of memory: the evaluation needed more than 1.0 GiB (rigger.evaluation_max_memory of the server configuration)")
	} else {
		must.StrContains(t, err.Error(), "out of memory: fatal error: out of memory")
	}
}

// A child that does not answer within the time is killed, and its end says
// so; the next write fails.
func TestRiggerChild_TimeLimit(t *testing.T) {
	ci.Parallel(t)

	c := startTestRiggerChild(t, "hang", RiggerProcessLimits{Memory: 64 << 20, Time: 300 * time.Millisecond})

	start := time.Now()

	_, err := c.Write([]byte("r"))
	must.NoError(t, err)

	_, err = c.Read(make([]byte, 1))
	must.Error(t, err)
	must.Less(t, 30*time.Second, time.Since(start))

	err = c.Wait()
	must.ErrorIs(t, err, errRiggerChildTime)
	must.EqError(t, err, "it was killed after the time limit of 300ms (rigger.evaluation_max_time of the server configuration)")
}

// The time is that of one evaluation: a child that answered and then waits
// for the next request longer than the time is not killed.
func TestRiggerChild_IdleIsNotKilled(t *testing.T) {
	ci.Parallel(t)

	c := startTestRiggerChild(t, "echo", RiggerProcessLimits{Memory: 64 << 20, Time: 300 * time.Millisecond})

	for range 2 {
		_, err := c.Write([]byte("ping"))
		must.NoError(t, err)

		answer := make([]byte, 4)
		_, err = io.ReadFull(c, answer)
		must.NoError(t, err)
		must.Eq(t, "ping", string(answer))

		time.Sleep(time.Second)
	}

	// Closed while it waits: it ends by itself, with no error.
	must.NoError(t, c.Close())
	must.NoError(t, c.Wait())
}

// A close while the child evaluates kills it at once.
func TestRiggerChild_CloseKillsABusyChild(t *testing.T) {
	ci.Parallel(t)

	c := startTestRiggerChild(t, "hang", RiggerProcessLimits{Memory: 64 << 20, Time: time.Hour})

	_, err := c.Write([]byte("r"))
	must.NoError(t, err)

	start := time.Now()

	must.NoError(t, c.Close())
	must.Error(t, c.Wait())
	must.Less(t, 30*time.Second, time.Since(start))
}

// A stack overflow of the child (its stack is bounded by its memory) ends
// it, and its end names the cause.
func TestRiggerChild_StackOverflow(t *testing.T) {
	ci.Parallel(t)

	// Room for an arena of the heap (64 MiB) beside the stack of 32 MiB on
	// Linux.
	c := startTestRiggerChild(t, "stack", RiggerProcessLimits{Memory: 256 << 20, Time: time.Minute})

	_, err := c.Write([]byte("r"))
	must.NoError(t, err)

	_, err = io.ReadAll(c)
	must.NoError(t, err)

	err = c.Wait()
	must.ErrorIs(t, err, errRiggerChildStack)
	must.StrContains(t, err.Error(), "a stack overflow: the evaluation went deeper than a stack of 32 MiB")
}

// A child that ends with an error of its own, or without an answer, says
// so.
func TestRiggerChild_Ends(t *testing.T) {
	ci.Parallel(t)

	c := startTestRiggerChild(t, "exit", RiggerProcessLimits{Memory: 64 << 20, Time: time.Minute})

	_, _ = c.Write([]byte("r"))
	_, _ = io.ReadAll(c)
	must.EqError(t, c.Wait(), "it ended with exit status 3: something broke")

	c = startTestRiggerChild(t, "quit", RiggerProcessLimits{Memory: 64 << 20, Time: time.Minute})

	_, _ = c.Write([]byte("r"))
	_, _ = io.ReadAll(c)
	must.EqError(t, c.Wait(), "it ended without an answer")
}

// A child that can't be started is an error of the start.
func TestRiggerChild_NotStarted(t *testing.T) {
	ci.Parallel(t)

	_, err := startRiggerChild(t.TempDir()+"/no-such-binary", nil, RiggerProcessLimits{Memory: 1, Time: time.Second})
	must.Error(t, err)
}
