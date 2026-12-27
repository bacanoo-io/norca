// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package executor

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

func TestIsExecutorOf(t *testing.T) {
	ci.Parallel(t)
	dir := filepath.Join(t.TempDir(), "my allocs", "a1", "web")
	config := func(file string) string { return `{"LogFile":"` + filepath.ToSlash(file) + `","LogLevel":"debug"}` }
	ours := config(filepath.Join(dir, "executor.out"))

	for _, args := range [][]string{
		{"norca", "executor", ours},
		append([]string{"norca", "executor"}, strings.Split(ours, " ")...), // some systems have only the line
		{"norca", "executor", config(filepath.Join(dir, "web-executor.out"))},
	} {
		must.True(t, isExecutorOf(args, dir), must.Sprint(args))
	}
	for _, args := range [][]string{
		nil,
		{"norca"},
		{"norca", "executor"},
		{"norca", "executor", "{}"},
		{"norca", "executor", "not json"},
		{"norca", "logmon", ours},
		{"tail", "-f", filepath.Join(dir, "executor.out")},
		{"norca", "executor", config(filepath.Join(dir+"2", "executor.out"))},
		{"norca", "executor", config(filepath.Join(filepath.Dir(dir), "db", "executor.out"))},
		{"norca", "executor", config(filepath.Join(dir, "local", "executor.out"))},
	} {
		must.False(t, isExecutorOf(args, dir), must.Sprint(args))
	}
}
