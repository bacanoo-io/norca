// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
)

// A table that lost its end gives an error that says what to do; the process goes on.
func TestBadgerStateDB_DamagedTable(t *testing.T) {
	dir := t.TempDir()
	db, err := NewBadgerStateDB(testlog.HCLogger(t), dir)
	must.NoError(t, err)
	must.NoError(t, db.PutAllocation(mock.Alloc()))
	must.NoError(t, db.Close())

	tables, err := filepath.Glob(filepath.Join(dir, stateDirName, "*.sst"))
	must.NoError(t, err)
	must.Positive(t, len(tables))
	info, err := os.Stat(tables[0])
	must.NoError(t, err)
	must.NoError(t, os.Truncate(tables[0], info.Size()/2))

	_, err = NewBadgerStateDB(testlog.HCLogger(t), dir)
	must.ErrorContains(t, err, filepath.Join(dir, stateDirName))
	must.ErrorContains(t, err, filepath.Base(tables[0]))
	must.ErrorContains(t, err, "to another place and start the agent again")
}
