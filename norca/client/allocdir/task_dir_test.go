// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocdir

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shoenig/test/must"
)

// Test that task dirs for image based isolation don't require root.
func TestTaskDir_NonRoot_Image(t *testing.T) {
	ci.Parallel(t)
	if os.Geteuid() == 0 {
		t.Skip("test should be run as non-root user")
	}
	tmp := t.TempDir()

	d := NewAllocDir(testlog.HCLogger(t), tmp, "test")
	defer d.Destroy()
	td := d.NewTaskDir(t1.Name)
	if err := d.Build(); err != nil {
		t.Fatalf("Build() failed: %v", err)
	}

	if err := td.Build(false); err != nil {
		t.Fatalf("TaskDir.Build failed: %v", err)
	}
}

// Test that task dirs with no isolation don't require root.
func TestTaskDir_NonRoot(t *testing.T) {
	ci.Parallel(t)
	if os.Geteuid() == 0 {
		t.Skip("test should be run as non-root user")
	}

	tmp := t.TempDir()

	d := NewAllocDir(testlog.HCLogger(t), tmp, "test")
	defer d.Destroy()
	td := d.NewTaskDir(t1.Name)
	if err := d.Build(); err != nil {
		t.Fatalf("Build() failed: %v", err)
	}

	if err := td.Build(false); err != nil {
		t.Fatalf("TaskDir.Build failed: %v", err)
	}

	// ${TASK_DIR}/alloc should not exist!
	if _, err := os.Stat(td.SharedTaskDir); !os.IsNotExist(err) {
		t.Fatalf("Expected a NotExist error for shared alloc dir in task dir: %q", td.SharedTaskDir)
	}
}

// The servers refuse such a name, but the client does not rely on it: the directory
// of the task would be that of all allocations, or one that other tasks use.
func TestTaskDir_Build_ReservedName(t *testing.T) {
	ci.Parallel(t)

	for _, name := range []string{"..", ".", "alloc", ".containers", ".templates"} {
		root := t.TempDir()
		d := NewAllocDir(testlog.HCLogger(t), root, "test")
		must.NoError(t, d.Build())
		before, err := os.Stat(d.AllocDir)
		must.NoError(t, err)

		must.ErrorContains(t, d.NewTaskDir(name).Build(false), "is reserved", must.Sprintf("name %q", name))

		after, err := os.Stat(d.AllocDir)
		must.NoError(t, err)
		must.Eq(t, before.Mode(), after.Mode())
		for _, dir := range []string{root, d.AllocDir, d.SharedDir} {
			_, err := os.Lstat(filepath.Join(dir, TaskSecrets))
			must.ErrorIs(t, err, os.ErrNotExist)
		}
		must.NoError(t, d.Destroy())
	}
}
