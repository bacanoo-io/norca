// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

func testFreeSpace(free *uint64) (*freeSpace, *bytes.Buffer) {
	var buf bytes.Buffer
	f := newFreeSpace(hclog.New(&hclog.LoggerOptions{Output: &buf, Level: hclog.Info}))
	f.free = func(string) (uint64, error) { return *free, nil }
	return f, &buf
}

func TestFreeSpace_Require(t *testing.T) {
	ci.Parallel(t)
	free := uint64(minFreeSpace - 1)
	f, _ := testFreeSpace(&free)
	parent := t.TempDir()
	dir := filepath.Join(parent, "not", "there", "yet")

	err := f.require("server", dir)
	must.ErrorContains(t, err, "are free on the disk of "+parent)
	must.ErrorContains(t, err, "the state of the server needs at least 256 MiB to start")

	free = minFreeSpace
	must.NoError(t, f.require("server", dir))
	must.Eq(t, map[string]string{"server": parent}, f.dirs)

	// Without a directory (dev mode), or an answer, the agent starts.
	f.free = func(string) (uint64, error) { return 0, errors.New("no answer") }
	must.NoError(t, f.require("client", ""))
	must.NoError(t, f.require("client", dir))
	must.MapLen(t, 1, f.dirs)
}

func TestFreeSpace_Report(t *testing.T) {
	ci.Parallel(t)
	free := uint64(lowFreeSpace)
	f, buf := testFreeSpace(&free)
	must.NoError(t, f.require("client", t.TempDir()))
	count := func(s string) int { return strings.Count(buf.String(), s) }
	now := time.Now()

	f.report(now)
	must.Eq(t, "", buf.String())

	// once at the crossing, then once an hour
	free--
	f.report(now)
	f.report(now.Add(time.Minute))
	must.Eq(t, 1, count("almost full"))
	f.report(now.Add(freeSpaceRepeat))
	must.Eq(t, 2, count("almost full"))

	free++
	f.report(now.Add(freeSpaceRepeat + time.Minute))
	f.report(now.Add(freeSpaceRepeat + 2*time.Minute))
	must.Eq(t, 1, count("has space again"))
	free--
	f.report(now.Add(freeSpaceRepeat + 3*time.Minute))
	must.Eq(t, 3, count("almost full"))
}

func TestFreeSpace_Disk(t *testing.T) {
	ci.Parallel(t)
	free, err := diskFree(t.TempDir())
	must.NoError(t, err)
	must.Positive(t, free)
}
