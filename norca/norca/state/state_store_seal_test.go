// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"
)

func TestStateStore_SealConfig(t *testing.T) {
	ci.Parallel(t)
	s := testStateStore(t)

	cfg, err := s.SealConfig(nil)
	must.NoError(t, err)
	must.Nil(t, cfg)

	ws := memdb.NewWatchSet()
	_, err = s.SealConfig(ws)
	must.NoError(t, err)

	in := &structs.SealConfig{
		Seals: []*structs.SealInfo{{Type: structs.SealTypeAEAD}},
		Rewrap: &structs.SealRewrap{
			ID: "rw1",
			To: []*structs.SealInfo{{Type: structs.SealTypeShares, KeyID: "k1", Threshold: 2, Shares: 3}},
		},
	}
	must.NoError(t, s.UpsertSealConfig(structs.SealConfigUpsertRequestType, 10, in))
	must.True(t, watchFired(ws))
	must.Eq(t, uint64(0), in.CreateIndex, must.Sprint("the input is not modified"))

	cfg, err = s.SealConfig(nil)
	must.NoError(t, err)
	must.Eq(t, uint64(10), cfg.CreateIndex)
	must.Eq(t, uint64(10), cfg.ModifyIndex)
	must.Eq(t, "rw1", cfg.Rewrap.ID)

	// Progress of the rewrap; other rewraps and repeats are ignored.
	must.NoError(t, s.SealRewrapDone(structs.SealRewrapDoneRequestType, 11, "rw1", "b"))
	must.NoError(t, s.SealRewrapDone(structs.SealRewrapDoneRequestType, 12, "rw1", "a"))
	must.NoError(t, s.SealRewrapDone(structs.SealRewrapDoneRequestType, 13, "rw1", "a"))
	must.NoError(t, s.SealRewrapDone(structs.SealRewrapDoneRequestType, 14, "other", "c"))
	cfg, err = s.SealConfig(nil)
	must.NoError(t, err)
	must.Eq(t, []string{"a", "b"}, cfg.Rewrap.Done)
	must.Eq(t, uint64(12), cfg.ModifyIndex)

	// A sealed server is recorded apart; once it takes part it moves to
	// done, and a done server never goes back to sealed.
	must.NoError(t, s.SealRewrapReport(structs.SealRewrapDoneRequestType, 15, "rw1", "c", true))
	must.NoError(t, s.SealRewrapReport(structs.SealRewrapDoneRequestType, 16, "rw1", "a", true))
	cfg, err = s.SealConfig(nil)
	must.NoError(t, err)
	must.Eq(t, []string{"c"}, cfg.Rewrap.Sealed)
	must.NoError(t, s.SealRewrapReport(structs.SealRewrapDoneRequestType, 17, "rw1", "c", false))
	cfg, err = s.SealConfig(nil)
	must.NoError(t, err)
	must.Eq(t, []string{"a", "b", "c"}, cfg.Rewrap.Done)
	must.SliceEmpty(t, cfg.Rewrap.Sealed)

	// Completion.
	must.NoError(t, s.UpsertSealConfig(structs.SealConfigUpsertRequestType, 20, &structs.SealConfig{
		Seals: cfg.Rewrap.To, LastRewrapID: "rw1",
	}))
	cfg, err = s.SealConfig(nil)
	must.NoError(t, err)
	must.Nil(t, cfg.Rewrap)
	must.Eq(t, uint64(10), cfg.CreateIndex)
	must.Eq(t, uint64(20), cfg.ModifyIndex)
	must.Eq(t, "k1", cfg.Seals[0].KeyID)

	index, err := s.Index(TableSealConfig)
	must.NoError(t, err)
	must.Eq(t, uint64(20), index)
}

func TestStateStore_SealRewrapAnswered(t *testing.T) {
	ci.Parallel(t)
	s := testStateStore(t)
	must.NoError(t, s.SealRewrapAnswered(structs.SealRewrapDoneRequestType, 5, "rw1"))
	propose := func(id string) *structs.SealConfig {
		return &structs.SealConfig{
			Seals:  []*structs.SealInfo{{Type: structs.SealTypeAEAD}},
			Rewrap: &structs.SealRewrap{ID: id, To: []*structs.SealInfo{{Type: structs.SealTypeShares, KeyID: id}}},
		}
	}
	current := func() *structs.SealConfig {
		cfg, err := s.SealConfig(nil)
		must.NoError(t, err)
		return cfg
	}

	must.NoError(t, s.CheckAndSetSealConfig(structs.SealConfigUpsertRequestType, 10, propose("rw1"), 0))
	must.ErrorIs(t, s.CheckAndSetSealConfig(structs.SealConfigUpsertRequestType, 11, propose("rw2"), 0), structs.ErrSealConfigChanged)
	must.ErrorIs(t, s.CheckAndSetSealConfig(structs.SealConfigUpsertRequestType, 12, propose("rw2"), 9), structs.ErrSealConfigChanged)
	must.Eq(t, uint64(10), current().ModifyIndex)
	must.Eq(t, "rw1", current().Rewrap.ID)

	// Another proposal takes the place of one, and an answer to the first is void.
	must.NoError(t, s.CheckAndSetSealConfig(structs.SealConfigUpsertRequestType, 13, propose("rw2"), 10))
	must.NoError(t, s.SealRewrapAnswered(structs.SealRewrapDoneRequestType, 14, "rw1"))
	must.True(t, current().Rewrap.Proposed())
	must.Eq(t, uint64(13), current().ModifyIndex)

	ws := memdb.NewWatchSet()
	_, err := s.SealConfig(ws)
	must.NoError(t, err)
	must.NoError(t, s.SealRewrapAnswered(structs.SealRewrapDoneRequestType, 15, "rw2"))
	must.True(t, watchFired(ws))
	must.False(t, current().Rewrap.Proposed())
	must.Eq(t, uint64(15), current().ModifyIndex)
	must.NoError(t, s.SealRewrapAnswered(structs.SealRewrapDoneRequestType, 16, "rw2"))
	must.Eq(t, uint64(15), current().ModifyIndex)
}
