// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package testutils

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// Log keeps what a driver logs.
type Log struct {
	mu   sync.Mutex
	text strings.Builder
}

// NewLog returns a logger for a driver with all levels on, and what it writes.
func NewLog() (hclog.Logger, *Log) {
	log := &Log{}
	return hclog.New(&hclog.LoggerOptions{Level: hclog.Trace, Output: log}), log
}

func (l *Log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

// String returns what was logged until now.
func (l *Log) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// NotContains checks that neither the log nor that of the executor of the task has the text,
// and that the log has something.
func (l *Log) NotContains(t *testing.T, task *drivers.TaskConfig, text string) {
	t.Helper()
	logged := l.String()
	must.NotEq(t, "", logged)
	files, err := filepath.Glob(filepath.Join(task.TaskDir().Dir, "*executor.out"))
	must.NoError(t, err)
	for _, file := range files {
		content, err := os.ReadFile(file)
		must.NoError(t, err)
		logged += string(content)
	}
	for _, line := range strings.Split(logged, "\n") {
		must.StrNotContains(t, line, text)
	}
}
