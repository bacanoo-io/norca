// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// procField reads a number of /proc/<pid>/<file>: the field after the line
// that starts with prefix.
func procField(t *testing.T, pid int, file, prefix string, field int) uint64 {
	t.Helper()

	f, err := os.Open(fmt.Sprintf("/proc/%d/%s", pid, file))
	must.NoError(t, err)

	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), prefix); ok {
			fields := strings.Fields(rest)
			must.True(t, len(fields) > field, must.Sprint(sc.Text()))

			v, err := strconv.ParseUint(fields[field], 10, 64)
			must.NoError(t, err)

			return v
		}
	}

	t.Fatalf("no %q in /proc/%d/%s", prefix, pid, file)

	return 0
}

// The child sets its own limits before it serves: its address space may
// grow by its memory, the soft limit of its heap is its memory, and its
// stack is bounded.
func TestRiggerChild_Limits(t *testing.T) {
	ci.Parallel(t)

	c := startTestRiggerChild(t, "limits", RiggerProcessLimits{Memory: 64 << 20, Time: time.Minute})

	_, err := c.Write([]byte("r"))
	must.NoError(t, err)

	line, err := bufio.NewReader(c).ReadString('\n')
	must.NoError(t, err)

	var mem, stack, before int64
	_, err = fmt.Sscanf(line, "limits %d %d %d\n", &mem, &stack, &before)
	must.NoError(t, err)
	must.Eq(t, 64<<20, mem, must.Sprint("GOMEMLIMIT"))
	must.Eq(t, 8<<20, stack, must.Sprint("the maximum stack"))

	// RLIMIT_AS is the address space when the limits were set plus the
	// memory (the soft and the hard limit).
	pid := c.cmd.Process.Pid
	soft := procField(t, pid, "limits", "Max address space", 0)
	hard := procField(t, pid, "limits", "Max address space", 1)
	must.Eq(t, soft, hard)
	must.Between(t, uint64(before)+64<<20, soft, uint64(before)+80<<20)

	must.NoError(t, c.Close())
}

// An allocation past the memory of the child ends it, and its end names the
// cause and the setting.
func TestRiggerChild_OutOfMemory(t *testing.T) {
	ci.Parallel(t)

	c := startTestRiggerChild(t, "alloc", RiggerProcessLimits{Memory: 64 << 20, Time: time.Minute})

	_, err := c.Write([]byte("r"))
	must.NoError(t, err)

	_, err = io.ReadAll(c)
	must.NoError(t, err)

	err = c.Wait()
	must.ErrorIs(t, err, errRiggerChildMemory)
	must.StrContains(t, err.Error(), "out of memory: the evaluation needed more than 64 MiB (rigger.evaluation_max_memory of the server configuration)")
}
