// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/secretstore/ubix/export/storage"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"
)

// setApplyStart replaces what writes the Raft entries of startRewrap and confirmRewrap.
func setApplyStart(s *Server, fn raftApplyFn) {
	s.seal.rewrapLock.Lock()
	defer s.seal.rewrapLock.Unlock()
	s.seal.applyStart = fn
}

// loseRewrapAnswer starts a rewrap whose entry is stored while its leader gets an error, as when
// the leadership ends before the entry is known to be committed: the caller gets no shares.
func loseRewrapAnswer(t *testing.T, s *Server, to string, afterEntry func()) {
	t.Helper()
	defer loseEntryAnswer(s, afterEntry)()
	var resp structs.KeyringRewrapResponse
	err := s.RPC("Keyring.Rewrap", &structs.KeyringRewrapRequest{
		To: to, WriteRequest: structs.WriteRequest{Region: s.Region()},
	}, &resp)
	must.ErrorContains(t, err, raft.ErrLeadershipLost.Error())
	must.Eq(t, 0, len(resp.Shares))
}

// loseEntryAnswer makes the entries of startRewrap and confirmRewrap be stored while the leader
// gets an error, until the returned function is called.
func loseEntryAnswer(s *Server, afterEntry func()) (restore func()) {
	setApplyStart(s, func(msgType structs.MessageType, msg any) (any, uint64, error) {
		if _, _, err := s.raftApply(msgType, msg); err != nil {
			return nil, 0, err
		}
		if afterEntry != nil {
			afterEntry()
		}
		return nil, 0, raft.ErrLeadershipLost
	})
	return func() { setApplyStart(s, s.raftApply) }
}

// sealsStay checks for a few seconds, in which a rewrap would be complete, that the region keeps
// its seals.
func sealsStay(t *testing.T, s *Server) {
	t.Helper()
	before, err := s.State().SealConfig(nil)
	must.NoError(t, err)
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		cfg, err := s.State().SealConfig(nil)
		must.NoError(t, err)
		must.Eq(t, before.Seals, cfg.Seals, must.Sprint("the region moved to a seal whose shares nobody has"))
	}
}

// waitRewrapDone waits until a rewrap is complete on a server and the server holds the key of the
// new shares seal only.
func waitRewrapDone(t *testing.T, s *Server, resp *structs.KeyringRewrapResponse) {
	t.Helper()
	waitLong(t, "the rewrap on "+s.config.NodeName, func() bool {
		cfg, err := s.State().SealConfig(nil)
		if err != nil || cfg == nil || cfg.Rewrap != nil || cfg.LastRewrapID != resp.RewrapID {
			return false
		}
		if to := cfg.Seals[0]; to.Type == structs.SealTypeShares {
			return slices.Equal(s.seal.heldSharesKeys(), []string{to.KeyID}) && s.encrypter.keystoreSharesKeyID() == to.KeyID
		}
		return len(s.seal.heldSharesKeys()) == 0 && s.encrypter.keystoreSharesKeyID() == ""
	})
}

// rewrapCanary is a server with a Variable and a value of the secret store, which the root key
// and the key of the core protect.
type rewrapCanary struct {
	t       *testing.T
	dir     string
	nodeID  string
	keyring *config.KeyringConfig
	s       *Server
	cleanup func()
}

func (c *rewrapCanary) start() {
	c.t.Helper()
	c.s, c.cleanup = testSealServer(c.t, c.dir, c.nodeID, 1, c.keyring)
	c.t.Cleanup(c.cleanup)
	testutil.WaitForLeader(c.t, c.s.RPC)
	c.nodeID = c.s.config.NodeID
}

// restart starts the server again and unseals it with shares, if there are any.
func (c *rewrapCanary) restart(shares []string) {
	c.t.Helper()
	c.cleanup()
	c.start()
	waitForSeal(c.t, "the seal configuration", func() bool { cfg, _ := c.s.State().SealConfig(nil); return cfg != nil })
	if len(shares) > 0 {
		must.True(c.t, c.s.seal.sealed())
	}
	for _, share := range shares {
		if c.s.seal.sealed() {
			sealUnseal(c.t, c.s, share)
		}
	}
	must.False(c.t, c.s.seal.sealed(), must.Sprint("the server does not unseal"))
}

func (c *rewrapCanary) write() {
	c.t.Helper()
	waitForKeyring(c.t, c.s)
	must.NoError(c.t, writeTestVariable(c.s, "nomad/jobs/canary", "v0"))
	waitForSeal(c.t, "a value in the secret store", func() bool {
		core, err := c.s.secretCore()
		return err == nil && core.Barrier().Put(context.Background(), &storage.Entry{Key: "secret/app", Value: []byte("v0")}) == nil
	})
}

func (c *rewrapCanary) read() {
	c.t.Helper()
	value, err := readTestVariable(c.s, "nomad/jobs/canary", false)
	must.NoError(c.t, err)
	must.Eq(c.t, "v0", value)
	waitForSeal(c.t, "the value of the secret store", func() bool {
		core, err := c.s.secretCore()
		if err != nil {
			return false
		}
		e, err := core.Barrier().Get(context.Background(), "secret/app")
		return err == nil && e != nil && string(e.Value) == "v0"
	})
}

// TestSealRewrap_LostAnswerNewRegion: the shares of the first rewrap of a new region reach nobody.
// The region stays uninitialized, also over a restart, and the rewrap can be run again.
func TestSealRewrap_LostAnswerNewRegion(t *testing.T) {
	ci.Parallel(t)
	c := &rewrapCanary{t: t, dir: filepath.Join(t.TempDir(), "seal1"), keyring: sharesSealConfig(2, 3)}
	c.start()
	waitForSeal(t, "leader", c.s.IsLeader)

	loseRewrapAnswer(t, c.s, structs.SealTypeShares, nil)
	sealsStay(t, c.s)
	must.True(t, c.s.seal.sealed())
	must.False(t, c.s.encrypter.hasKeys(), must.Sprint("a root key wrapped by a seal whose shares nobody has"))
	loseRewrapAnswer(t, c.s, structs.SealTypeShares, nil)

	c.cleanup()
	c.start()
	waitForSeal(t, "the seal configuration", func() bool { cfg, _ := c.s.State().SealConfig(nil); return cfg != nil })
	resp := sealRewrap(t, c.s, structs.SealTypeShares)
	must.Eq(t, 3, len(resp.Shares))
	c.write()
	waitRewrapDone(t, c.s, resp)
	c.restart(resp.Shares)
	c.read()
}

// TestSealRewrap_LostAnswerWithKeyring: the shares of a rewrap of a region with keys reach nobody.
// The seal of before opens the region, also after a restart, until the rewrap is run again.
func TestSealRewrap_LostAnswerWithKeyring(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct{ name, from, again string }{
		{"aead to shares", structs.SealTypeAEAD, structs.SealTypeShares},
		{"shares to shares", structs.SealTypeShares, structs.SealTypeShares},
		{"shares to shares, then aead", structs.SealTypeShares, structs.SealTypeAEAD},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			c := &rewrapCanary{t: t, dir: filepath.Join(t.TempDir(), "seal1")}
			var old []string
			if tc.from == structs.SealTypeShares {
				c.keyring = sharesSealConfig(2, 3)
			}
			c.start()
			waitForSeal(t, "leader", c.s.IsLeader)
			if tc.from == structs.SealTypeShares {
				first := sealRewrap(t, c.s, structs.SealTypeShares)
				waitForKeyring(t, c.s)
				waitRewrapDone(t, c.s, first)
				old = first.Shares
			}
			c.write()
			held, wraps := c.s.seal.heldSharesKeys(), c.s.secretCoreEnvelope().Seals()

			loseRewrapAnswer(t, c.s, structs.SealTypeShares, nil)
			sealsStay(t, c.s)
			must.Eq(t, held, c.s.seal.heldSharesKeys())
			must.Eq(t, wraps, c.s.secretCoreEnvelope().Seals())
			c.read()
			c.restart(old)
			c.read()

			resp := sealRewrap(t, c.s, tc.again)
			waitRewrapDone(t, c.s, resp)
			c.restart(resp.Shares)
			c.read()
		})
	}
}

// TestSealRewrap_LostAnswerLeaderChange: the leadership moves to another server after the entry
// of the rewrap, and its answer is lost. The rewrap is run again on the new leader.
func TestSealRewrap_LostAnswerLeaderChange(t *testing.T) {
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
			loseRewrapAnswer(t, old, structs.SealTypeShares, func() { moveLeadership(t, old) })
			c.waitAnotherLeader(old)
			for _, s := range c.servers {
				waitForSeal(t, "the entry on "+s.config.NodeName, func() bool { cfg, _ := s.State().SealConfig(nil); return cfg != nil })
			}
			sealsStay(t, c.leader())

			resp := c.rewrapToShares()
			finishRewrap(t, c, resp, tc.keyring != nil)

			c.waitStable()
			dir, nodeID := c.stop(c.followers()[0])
			restarted := c.restart(dir, nodeID)
			waitForSeal(t, "the seal configuration", func() bool {
				cfg, _ := restarted.State().SealConfig(nil)
				return cfg != nil && cfg.LastRewrapID == resp.RewrapID
			})
			must.True(t, restarted.seal.sealed())
			unsealVia(t, c.leader(), restarted, resp.Shares[:resp.Config.Rewrap.To[0].Threshold])
			waitForKeyOn(t, restarted, activeKeyID(t, c.leader()))
		})
	}
}

// moveLeadership gives the leadership of a server to another one.
func moveLeadership(t *testing.T, s *Server) {
	t.Helper()
	waitLong(t, "the leadership to move", func() bool {
		if s.IsLeader() {
			_ = s.raft.LeadershipTransfer().Error() // tried again while it leads
		}
		return !s.IsLeader()
	})
}

// waitAnotherLeader waits until all servers follow another leader than old, which has given the
// leadership away. It can win the election after that, and gives it away again then.
func (c *sealTestCluster) waitAnotherLeader(old *Server) {
	c.t.Helper()
	waitLong(c.t, "another leader", func() bool {
		moveLeadership(c.t, old)
		c.waitStable()
		return c.leader() != old
	})
}

// rewrapToShares runs a rewrap to shares until it has begun and is confirmed. When the leader
// changes meanwhile, the answer is that the rewrap is to be run again.
func (c *sealTestCluster) rewrapToShares() (resp *structs.KeyringRewrapResponse) {
	c.t.Helper()
	waitForSeal(c.t, "a confirmed rewrap", func() bool {
		resp = &structs.KeyringRewrapResponse{}
		leader := c.leader()
		err := leader.RPC("Keyring.Rewrap", &structs.KeyringRewrapRequest{
			To: structs.SealTypeShares, WriteRequest: structs.WriteRequest{Region: leader.Region()},
		}, resp)
		if err == nil {
			err = confirmCertain(c.t, leader, resp.RewrapID)
		}
		if err != nil {
			c.t.Logf("the rewrap is run again: %v", err)
		}
		return err == nil
	})
	return resp
}

// finishRewrap waits until every server of a cluster has finished a rewrap to shares. The servers
// of a new region are unsealed with the shares.
func finishRewrap(t *testing.T, c *sealTestCluster, resp *structs.KeyringRewrapResponse, unseal bool) {
	t.Helper()
	if unseal {
		for _, s := range c.servers {
			waitForSeal(t, "the seal on "+s.config.NodeName, func() bool { return s.seal.sharesInfo() != nil })
			if s.seal.sealed() {
				unsealVia(t, c.leader(), s, resp.Shares[:2])
			}
		}
	}
	for _, s := range c.servers {
		waitForKeyring(t, s)
		waitRewrapDone(t, s, resp)
	}
}

// TestSealRewrap_TwoAtOnce: rewraps that are started at the same time replace each other until one
// is confirmed. Who is told that their rewrap has begun has the shares of the region.
func TestSealRewrap_TwoAtOnce(t *testing.T) {
	ci.Parallel(t)
	c := &rewrapCanary{t: t, dir: filepath.Join(t.TempDir(), "seal1"), keyring: sharesSealConfig(2, 3)}
	c.start()
	waitForSeal(t, "leader", c.s.IsLeader)

	var lock sync.Mutex
	answers := map[string][]string{} // the shares by the ID of their key
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			var resp structs.KeyringRewrapResponse
			err := c.s.RPC("Keyring.Rewrap", &structs.KeyringRewrapRequest{
				To: structs.SealTypeShares, WriteRequest: structs.WriteRequest{Region: c.s.Region()},
			}, &resp)
			if err != nil || confirmRewrap(c.s, resp.RewrapID) != nil {
				return
			}
			lock.Lock()
			defer lock.Unlock()
			answers[resp.Config.Rewrap.To[0].KeyID] = resp.Shares
		})
	}
	wg.Wait()
	must.Positive(t, len(answers))
	c.write()
	waitRewrapComplete(t, c.s, structs.SealTypeShares)
	cfg, err := c.s.State().SealConfig(nil)
	must.NoError(t, err)
	shares := answers[cfg.Seals[0].KeyID]
	must.Eq(t, 3, len(shares), must.Sprint("nobody has the shares of the region"))
	c.restart(shares)
	c.read()
}

// TestSealRewrap_SealsChangedAtOnce: a rewrap starts from the seals that it has read. When others
// are written before its entry, it does not bring the old ones back.
func TestSealRewrap_SealsChangedAtOnce(t *testing.T) {
	ci.Parallel(t)
	c := &rewrapCanary{t: t, dir: filepath.Join(t.TempDir(), "seal1")}
	c.start()
	c.write()
	setApplyStart(c.s, func(msgType structs.MessageType, msg any) (any, uint64, error) {
		_, _, err := c.s.raftApply(structs.SealConfigUpsertRequestType|structs.IgnoreUnknownTypeFlag,
			&structs.SealConfigUpsertRequest{Config: &structs.SealConfig{
				Seals: []*structs.SealInfo{{Type: structs.SealTypeAEAD}}, LastRewrapID: "other",
			}})
		must.NoError(t, err)
		return c.s.raftApply(msgType, msg)
	})
	var out structs.KeyringRewrapResponse
	err := c.s.RPC("Keyring.Rewrap", &structs.KeyringRewrapRequest{
		To: structs.SealTypeShares, WriteRequest: structs.WriteRequest{Region: c.s.Region()},
	}, &out)
	must.ErrorContains(t, err, "run it again")
	must.Eq(t, 0, len(out.Shares))
	cfg, err := c.s.State().SealConfig(nil)
	must.NoError(t, err)
	must.Eq(t, "other", cfg.LastRewrapID)
	must.Nil(t, cfg.Rewrap)
	must.SliceEmpty(t, c.s.seal.heldSharesKeys())

	setApplyStart(c.s, c.s.raftApply)
	resp := sealRewrap(t, c.s, structs.SealTypeShares)
	waitRewrapDone(t, c.s, resp)
	c.restart(resp.Shares)
	c.read()
}

// TestSealRewrap_LostAnswerToAEAD: a rewrap to aead has no shares to lose. It goes on although
// its answer is an error.
func TestSealRewrap_LostAnswerToAEAD(t *testing.T) {
	ci.Parallel(t)
	c := &rewrapCanary{t: t, dir: filepath.Join(t.TempDir(), "seal1"), keyring: sharesSealConfig(2, 3)}
	c.start()
	waitForSeal(t, "leader", c.s.IsLeader)
	waitRewrapDone(t, c.s, sealRewrap(t, c.s, structs.SealTypeShares))
	c.write()
	loseRewrapAnswer(t, c.s, structs.SealTypeAEAD, nil)
	waitRewrapComplete(t, c.s, structs.SealTypeAEAD)
	waitForSeal(t, "shares wraps dropped", func() bool { return c.s.encrypter.keystoreSharesKeyID() == "" })
	c.restart(nil)
	c.read()
}

// TestSealRewrap_LateCompletion: a leader that was held up before it completes a rewrap does not
// bring the seals of that rewrap back when the region has moved on.
func TestSealRewrap_LateCompletion(t *testing.T) {
	ci.Parallel(t)
	c := &rewrapCanary{t: t, dir: filepath.Join(t.TempDir(), "seal1"), keyring: sharesSealConfig(2, 3)}
	c.start()
	waitForSeal(t, "leader", c.s.IsLeader)
	first := sealRewrap(t, c.s, structs.SealTypeShares)
	waitForKeyring(t, c.s)
	waitRewrapDone(t, c.s, first)
	cfg, err := c.s.State().SealConfig(nil)
	must.NoError(t, err)
	late := cfg.Copy()
	late.Rewrap = &structs.SealRewrap{ID: first.RewrapID, To: cfg.Seals, Done: []string{c.s.seal.localID()}}

	second := sealRewrap(t, c.s, structs.SealTypeShares)
	waitRewrapDone(t, c.s, second)
	c.s.seal.lock.Lock()
	c.s.seal.rewrapped = first.RewrapID
	c.s.seal.lock.Unlock()
	must.NoError(t, c.s.seal.completeRewrap(late))
	cfg, err = c.s.State().SealConfig(nil)
	must.NoError(t, err)
	must.Eq(t, second.RewrapID, cfg.LastRewrapID)
}
