// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"
)

// confirmCertain confirms a rewrap as the command does: again while the answer leaves the result
// open, as during an election.
func confirmCertain(t *testing.T, s *Server, rewrapID string) error {
	t.Helper()
	var err error
	waitForSeal(t, "a certain answer to the confirmation", func() bool {
		err = confirmRewrap(s, rewrapID)
		_, _, refused := structs.CodeFromRPCCodedErr(err)
		return err == nil || refused
	})
	return err
}

// confirmRefused checks that a confirmation is refused for good: the caller has to run the rewrap
// again.
func confirmRefused(t *testing.T, s *Server, rewrapID, reason string) {
	t.Helper()
	err := confirmCertain(t, s, rewrapID)
	must.ErrorContains(t, err, reason)
	code, _, ok := structs.CodeFromRPCCodedErr(err)
	must.True(t, ok)
	must.Eq(t, http.StatusConflict, code)
}

// rewrapWaits checks that the seal status of the region shows that a rewrap waits for its
// confirmation, and that nothing uses the new seal.
func rewrapWaits(t *testing.T, s *Server, resp *structs.KeyringRewrapResponse) {
	t.Helper()
	sealsStay(t, s)
	var status structs.SealStatusResponse
	must.NoError(t, s.RPC("Operator.SealStatus", &structs.SealStatusRequest{
		QueryOptions: structs.QueryOptions{Region: s.Region()},
	}, &status))
	must.Eq(t, resp.RewrapID, status.Config.Rewrap.ID)
	must.True(t, status.Config.Rewrap.Unconfirmed)
	must.SliceEmpty(t, status.Config.Rewrap.Done)
	must.SliceEmpty(t, status.Config.Rewrap.Sealed)
	must.NotEq(t, resp.Config.Rewrap.To[0].KeyID, s.encrypter.keystoreSharesKeyID())
}

// TestSealRewrap_UnconfirmedNewRegion: the answer with the first shares of a region is lost on its
// way. The region stays uninitialized, and the next rewrap replaces the lost one.
func TestSealRewrap_UnconfirmedNewRegion(t *testing.T) {
	ci.Parallel(t)
	c := &rewrapCanary{t: t, dir: filepath.Join(t.TempDir(), "seal1"), keyring: sharesSealConfig(2, 3)}
	c.start()
	waitForSeal(t, "leader", c.s.IsLeader)

	lost := proposeRewrap(t, c.s, structs.SealTypeShares)
	must.Eq(t, 3, len(lost.Shares))
	must.True(t, lost.Config.Rewrap.Unconfirmed)
	rewrapWaits(t, c.s, lost)
	must.True(t, c.s.seal.sealed())
	must.False(t, c.s.encrypter.hasKeys())

	// Replaced: its confirmation comes too late, and the leader forgets its key.
	next := proposeRewrap(t, c.s, structs.SealTypeShares)
	confirmRefused(t, c.s, lost.RewrapID, "its shares are void")
	must.Eq(t, []string{next.Config.Rewrap.To[0].KeyID}, c.s.seal.heldSharesKeys())

	// After a restart nothing in the region has the key of the new seal.
	c.cleanup()
	c.start()
	waitForSeal(t, "the seal configuration", func() bool { cfg, _ := c.s.State().SealConfig(nil); return cfg != nil })
	confirmRefused(t, c.s, next.RewrapID, "run the rewrap again")
	rewrapWaits(t, c.s, next)

	resp := sealRewrap(t, c.s, structs.SealTypeShares)
	c.write()
	waitRewrapDone(t, c.s, resp)
	c.restart(resp.Shares)
	c.read()
}

// TestSealRewrap_UnconfirmedWithKeyring: the answer with the shares of a region with keys is lost
// on its way. The seal of before opens the region over a restart, and the rewrap can be confirmed
// late or be run again.
func TestSealRewrap_UnconfirmedWithKeyring(t *testing.T) {
	ci.Parallel(t)
	for _, from := range []string{structs.SealTypeAEAD, structs.SealTypeShares} {
		t.Run("from "+from, func(t *testing.T) {
			ci.Parallel(t)
			c := &rewrapCanary{t: t, dir: filepath.Join(t.TempDir(), "seal1")}
			if from == structs.SealTypeShares {
				c.keyring = sharesSealConfig(2, 3)
			}
			c.start()
			waitForSeal(t, "leader", c.s.IsLeader)
			var old []string
			if from == structs.SealTypeShares {
				first := sealRewrap(t, c.s, structs.SealTypeShares)
				waitForKeyring(t, c.s)
				waitRewrapDone(t, c.s, first)
				old = first.Shares
			}
			c.write()
			held := c.s.seal.heldSharesKeys()

			lost := proposeRewrap(t, c.s, structs.SealTypeShares)
			rewrapWaits(t, c.s, lost)
			must.Eq(t, held, c.s.seal.heldSharesKeys(), must.Sprint("the key of a rewrap that waits is held"))
			resp := proposeRewrap(t, c.s, structs.SealTypeShares)
			confirmRefused(t, c.s, lost.RewrapID, "its shares are void")

			if len(old) > 0 {
				// Sealed, the leader can't tell whether it can use the new seal.
				c.cleanup()
				c.start()
				waitForSeal(t, "the seal configuration", func() bool { cfg, _ := c.s.State().SealConfig(nil); return cfg != nil })
				must.True(t, structs.IsErrSealed(confirmRewrap(c.s, resp.RewrapID)))
			}
			c.restart(old)
			c.read()
			rewrapWaits(t, c.s, resp)

			must.NoError(t, confirmRewrap(c.s, resp.RewrapID))
			waitRewrapDone(t, c.s, resp)
			c.restart(resp.Shares)
			c.read()
		})
	}
}

// TestSealRewrap_ConfirmRepeated: a confirmation whose answer is lost is sent again, and then it
// is no matter whether the first one is stored, or the rewrap complete.
func TestSealRewrap_ConfirmRepeated(t *testing.T) {
	ci.Parallel(t)
	c := &rewrapCanary{t: t, dir: filepath.Join(t.TempDir(), "seal1"), keyring: sharesSealConfig(2, 3)}
	c.start()
	waitForSeal(t, "leader", c.s.IsLeader)
	resp := proposeRewrap(t, c.s, structs.SealTypeShares)

	setApplyStart(c.s, func(structs.MessageType, any) (any, uint64, error) { return nil, 0, raft.ErrLeadershipLost })
	must.ErrorContains(t, confirmRewrap(c.s, resp.RewrapID), raft.ErrLeadershipLost.Error())
	rewrapWaits(t, c.s, resp)

	restore := loseEntryAnswer(c.s, nil)
	must.ErrorContains(t, confirmRewrap(c.s, resp.RewrapID), raft.ErrLeadershipLost.Error())
	restore()
	must.NoError(t, confirmRewrap(c.s, resp.RewrapID))
	c.write()
	waitRewrapDone(t, c.s, resp)
	cfg, err := c.s.State().SealConfig(nil)
	must.NoError(t, err)
	must.NoError(t, confirmRewrap(c.s, resp.RewrapID))
	after, err := c.s.State().SealConfig(nil)
	must.NoError(t, err)
	must.Eq(t, cfg.ModifyIndex, after.ModifyIndex)

	c.restart(resp.Shares)
	c.read()
}

// TestSealRewrap_ConfirmLeaderChange: the leadership moves between the answer with the shares and
// the confirmation. In a region with keys the new leader takes the key of the new seal from the
// record; in a new region nobody has it, and the rewrap is run again.
func TestSealRewrap_ConfirmLeaderChange(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name    string
		keyring *config.KeyringConfig
	}{
		{"new region", sharesSealConfig(2, 3)},
		{"region with a keyring", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			c := newSealTestCluster(t, 3, tc.keyring, nil)
			c.waitStable()
			if tc.keyring == nil {
				for _, s := range c.servers {
					waitForKeyring(t, s)
				}
			}
			old := c.leader()
			resp := proposeRewrap(t, old, structs.SealTypeShares)
			moveLeadership(t, old)
			waitForSeal(t, "another leader", func() bool { return !old.IsLeader() && c.leader() != old })
			c.waitStable()
			if tc.keyring != nil {
				confirmRefused(t, c.leader(), resp.RewrapID, "run the rewrap again")
				resp = proposeRewrap(t, c.leader(), structs.SealTypeShares)
			}
			// through a server that does not lead
			must.NoError(t, confirmCertain(t, c.followers()[0], resp.RewrapID))
			finishRewrap(t, c, resp, tc.keyring != nil)
		})
	}
}

// TestSealRewrap_LeaderChangeAfterConfirm: the first rewrap of a region is confirmed, and its
// leader, which alone has the key of the seal, is lost before the answer. The caller has the
// shares, and the new leader is unsealed with them.
func TestSealRewrap_LeaderChangeAfterConfirm(t *testing.T) {
	ci.Parallel(t)
	c := newSealTestCluster(t, 3, sharesSealConfig(2, 3), nil)
	c.waitStable()
	old := c.leader()
	resp := proposeRewrap(t, old, structs.SealTypeShares)
	restore := loseEntryAnswer(old, func() { moveLeadership(t, old) })
	must.ErrorContains(t, confirmRewrap(old, resp.RewrapID), raft.ErrLeadershipLost.Error())
	restore()
	waitForSeal(t, "another leader", func() bool { return !old.IsLeader() && c.leader() != old })
	must.NoError(t, confirmCertain(t, c.leader(), resp.RewrapID))
	c.waitStable()
	finishRewrap(t, c, resp, true)
}

// TestSealRewrap_ConfirmWithoutRootKey: the root key that wraps the key of the new seal is gone
// when the confirmation comes. A rewrap that begins then would never end.
func TestSealRewrap_ConfirmWithoutRootKey(t *testing.T) {
	ci.Parallel(t)
	c := &rewrapCanary{t: t, dir: filepath.Join(t.TempDir(), "seal1")}
	c.start()
	c.write()
	resp := proposeRewrap(t, c.s, structs.SealTypeShares)
	cfg, err := c.s.State().SealConfig(nil)
	must.NoError(t, err)
	cfg = cfg.Copy()
	cfg.Rewrap.Keys[0].Wraps[0].KeyID = uuid.Generate()
	_, _, err = c.s.raftApply(structs.SealConfigUpsertRequestType|structs.IgnoreUnknownTypeFlag,
		&structs.SealConfigUpsertRequest{Config: cfg})
	must.NoError(t, err)

	confirmRefused(t, c.s, resp.RewrapID, "run the rewrap again")
	rewrapWaits(t, c.s, resp)
	resp = sealRewrap(t, c.s, structs.SealTypeShares)
	waitRewrapDone(t, c.s, resp)
	c.restart(resp.Shares)
	c.read()
}

// TestSealRewrap_ConfirmRequest: a rewrap to aead has no shares and begins without a confirmation;
// one is no fault. A confirmation needs an ID and the rights of the rewrap.
func TestSealRewrap_ConfirmRequest(t *testing.T) {
	ci.Parallel(t)
	c := &rewrapCanary{t: t, dir: filepath.Join(t.TempDir(), "seal1"), keyring: sharesSealConfig(2, 3)}
	c.start()
	waitForSeal(t, "leader", c.s.IsLeader)
	confirmRefused(t, c.s, uuid.Generate(), "its shares are void")
	must.ErrorContains(t, confirmRewrap(c.s, ""), "ID of the rewrap is required")
	waitRewrapDone(t, c.s, sealRewrap(t, c.s, structs.SealTypeShares))
	resp := proposeRewrap(t, c.s, structs.SealTypeAEAD)
	must.False(t, resp.Config.Rewrap.Unconfirmed)
	must.NoError(t, confirmRewrap(c.s, resp.RewrapID))
	waitRewrapDone(t, c.s, resp)
	must.NoError(t, confirmRewrap(c.s, resp.RewrapID))
}

func TestSealRewrap_ConfirmACL(t *testing.T) {
	ci.Parallel(t)
	s, root, cleanup := TestACLServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	read := mock.CreatePolicyAndToken(t, s.State(), 1001, "read", mock.NodePolicy(acl.PolicyWrite)+` operator { policy = "read" }`)
	write := mock.CreatePolicyAndToken(t, s.State(), 1003, "write", `operator { policy = "write" }`)
	confirm := func(token string) error {
		return s.RPC("Keyring.ConfirmRewrap", &structs.KeyringRewrapConfirmRequest{
			RewrapID: "rw1", WriteRequest: structs.WriteRequest{Region: s.Region(), AuthToken: token},
		}, new(structs.GenericResponse))
	}
	must.EqError(t, confirm(""), structs.ErrPermissionDenied.Error())
	must.EqError(t, confirm(read.SecretID), structs.ErrPermissionDenied.Error())
	must.ErrorContains(t, confirm(write.SecretID), "its shares are void")
	must.ErrorContains(t, confirm(root.SecretID), "its shares are void")
}
