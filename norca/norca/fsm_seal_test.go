// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestFSM_SealConfig(t *testing.T) {
	ci.Parallel(t)
	fsm := testFSM(t)

	buf, err := structs.Encode(structs.SealConfigUpsertRequestType|structs.IgnoreUnknownTypeFlag,
		structs.SealConfigUpsertRequest{Config: &structs.SealConfig{
			Seals: []*structs.SealInfo{{Type: structs.SealTypeAEAD}},
			Rewrap: &structs.SealRewrap{ID: "rw1", To: []*structs.SealInfo{
				{Type: structs.SealTypeShares, KeyID: "k1", Threshold: 2, Shares: 3, KeyCheck: []byte("check")},
			}},
		}})
	must.NoError(t, err)
	must.Nil(t, fsm.Apply(makeLog(buf)))

	buf, err = structs.Encode(structs.SealRewrapDoneRequestType|structs.IgnoreUnknownTypeFlag,
		structs.SealRewrapDoneRequest{RewrapID: "rw1", ServerID: "s1"})
	must.NoError(t, err)
	must.Nil(t, fsm.Apply(makeLog(buf)))

	cfg, err := fsm.State().SealConfig(nil)
	must.NoError(t, err)
	must.NotNil(t, cfg)
	must.Eq(t, []string{"s1"}, cfg.Rewrap.Done)
	must.Eq(t, []byte("check"), cfg.Rewrap.To[0].KeyCheck)

	fsm2 := testSnapshotRestore(t, fsm)
	got, err := fsm2.State().SealConfig(nil)
	must.NoError(t, err)
	must.Eq(t, cfg, got)
}

// A rewrap to shares is a proposal until the answer with its shares is recorded, also after a
// restore of a snapshot, and an entry that expects other seals changes nothing.
func TestFSM_SealRewrapAnswered(t *testing.T) {
	ci.Parallel(t)
	fsm := testFSM(t)
	apply := func(msgType structs.MessageType, req any) any {
		buf, err := structs.Encode(msgType|structs.IgnoreUnknownTypeFlag, req)
		must.NoError(t, err)
		return fsm.Apply(makeLog(buf))
	}
	start := func(id string, checkIndex uint64) any {
		return apply(structs.SealConfigUpsertRequestType, structs.SealConfigUpsertRequest{
			Check: true, CheckIndex: checkIndex,
			Config: &structs.SealConfig{Rewrap: &structs.SealRewrap{ID: id, To: []*structs.SealInfo{
				{Type: structs.SealTypeShares, KeyID: "key-" + id, Threshold: 2, Shares: 3},
			}}},
		})
	}
	config := func(fsm *nomadFSM) *structs.SealConfig {
		cfg, err := fsm.State().SealConfig(nil)
		must.NoError(t, err)
		return cfg
	}

	must.Nil(t, start("rw1", 0))
	err, _ := start("rw2", 0).(error)
	must.ErrorIs(t, err, structs.ErrSealConfigChanged)
	must.Eq(t, "rw1", config(fsm).Rewrap.ID)
	must.True(t, config(fsm).Rewrap.Proposed())
	must.True(t, config(testSnapshotRestore(t, fsm)).Rewrap.Proposed())

	must.Nil(t, apply(structs.SealRewrapDoneRequestType, structs.SealRewrapDoneRequest{RewrapID: "rw1", ServerID: "s1", Answered: true}))
	must.False(t, config(fsm).Rewrap.Proposed())
	must.SliceEmpty(t, config(fsm).Rewrap.Done, must.Sprint("the answer is no report of wrapped keys"))
	must.False(t, config(testSnapshotRestore(t, fsm)).Rewrap.Proposed())
}
