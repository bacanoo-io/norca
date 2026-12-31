// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"regexp"
	"runtime"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

var regexpMAC = regexp.MustCompile(regexpMACText)

func asRecoverable(err error, to *structs.Recoverable) bool { return errors.As(err, to) }

func mustHaveMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return // it has other rights
	}
	info, err := os.Stat(path)
	must.NoError(t, err)
	must.Eq(t, want, info.Mode())
}

func contextWithin(t *testing.T, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(t.Context(), d)
}
