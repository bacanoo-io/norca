// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package checkstore

import (
	"errors"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// fullDisk is a state store that does not take the results of the checks in no.
type fullDisk struct {
	state.StateDB
	no   map[structs.CheckID]bool
	puts int
}

func (d *fullDisk) PutCheckResult(allocID string, result *structs.CheckQueryResult) error {
	if d.no[result.ID] {
		return errors.New("no space left on device")
	}
	d.puts++
	return d.StateDB.PutCheckResult(allocID, result)
}

// The next result writes the status that the disk did not take, also when it has not changed.
func TestShim_Set_FullDisk(t *testing.T) {
	ci.Parallel(t)
	logger := testlog.HCLogger(t)
	disk := &fullDisk{StateDB: state.NewMemDB(logger), no: map[structs.CheckID]bool{}}
	s := NewStore(logger, disk)
	must.NoError(t, s.Set("a", newQR("id", failure)))
	disk.no["id"] = true
	must.Error(t, s.Set("a", newQR("id", success)))
	must.Eq(t, success, s.List("a")["id"].Status)
	disk.no["id"] = false
	for range 3 {
		must.NoError(t, s.Set("a", newQR("id", success)))
	}
	must.Eq(t, success, NewStore(logger, disk).List("a")["id"].Status)
	must.Eq(t, 2, disk.puts, must.Sprint("a status that is saved is not written again"))
}

// A check whose reset cannot be saved does not keep the others from theirs.
func TestShim_Reset_FullDisk(t *testing.T) {
	ci.Parallel(t)
	logger := testlog.HCLogger(t)
	disk := &fullDisk{StateDB: state.NewMemDB(logger), no: map[structs.CheckID]bool{}}
	s := NewStore(logger, disk)
	ids := []structs.CheckID{"id1", "id2", "id3"}
	for _, id := range ids {
		must.NoError(t, s.Set("a", newQR(string(id), success)))
	}
	disk.no["id1"], disk.no["id2"] = true, true
	err := s.Reset("a", ids)
	must.Error(t, err)
	must.StrContains(t, err.Error(), "no space left")
	for _, id := range ids {
		must.Eq(t, pending, s.Get("a", id).Status)
	}
	must.Eq(t, pending, NewStore(logger, disk).Get("a", "id3").Status)
}

// A result counts only when nothing has happened to the check since it began.
func TestShim_Replace(t *testing.T) {
	ci.Parallel(t)
	logger := testlog.HCLogger(t)
	db := state.NewMemDB(logger)
	s := NewStore(logger, db)
	must.Nil(t, s.Get("a", "id"))
	must.False(t, s.Replace("a", nil, newQR("id", success)))

	must.NoError(t, s.Set("a", newQR("id", pending)))
	before := s.Get("a", "id")
	must.True(t, s.Replace("a", before, newQR("id", success)))
	must.Eq(t, success, s.Get("a", "id").Status)
	must.False(t, s.Replace("a", before, newQR("id", failure)))
	must.Eq(t, success, NewStore(logger, db).Get("a", "id").Status)

	// also a pending one is another one after a reset
	must.NoError(t, s.Reset("a", []structs.CheckID{"id"}))
	before = s.Get("a", "id")
	must.NoError(t, s.Reset("a", []structs.CheckID{"id"}))
	must.False(t, s.Replace("a", before, newQR("id", success)))

	before = s.Get("a", "id")
	must.NoError(t, s.Purge("a"))
	must.False(t, s.Replace("a", before, newQR("id", success)))
	must.MapEmpty(t, NewStore(logger, db).List("a"))
}
