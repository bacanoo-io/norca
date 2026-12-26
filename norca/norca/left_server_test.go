// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	autopilot "github.com/hashicorp/raft-autopilot"
	"github.com/hashicorp/serf/serf"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
)

// startNamedServer starts a server of three with a data directory. An address of nil is a new
// one. Its Raft is slower than that of the other tests, so that the leader stays under load.
func startNamedServer(t *testing.T, name, id, dir string, addr *net.TCPAddr, cb func(*Config)) *Server {
	t.Helper()
	s, cleanup := TestServer(t, func(c *Config) {
		c.NodeName, c.NodeID, c.DataDir = name, id, dir
		c.DevMode = false
		c.BootstrapExpect = 3
		c.NumSchedulers = 0
		c.RaftConfig.HeartbeatTimeout = 500 * time.Millisecond
		c.RaftConfig.ElectionTimeout = 500 * time.Millisecond
		c.RaftConfig.LeaderLeaseTimeout = 400 * time.Millisecond
		if addr != nil {
			c.RPCAddr = addr
		}
		if cb != nil {
			cb(c)
		}
	})
	t.Cleanup(cleanup)
	return s
}

func waitForRegion(t *testing.T, what string, cond func() error) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(cond), wait.Timeout(30*time.Second),
		wait.Gap(20*time.Millisecond)), must.Sprintf("waiting for %s", what))
}

func leaderOf(servers []*Server) *Server {
	for _, s := range servers {
		if s.IsLeader() {
			return s
		}
	}
	return nil
}

// onlyVoters returns nil when the Raft configuration has these servers only, by their ID and
// address, all as voters.
func onlyVoters(servers []*Server) error {
	leader := leaderOf(servers)
	if leader == nil {
		return fmt.Errorf("no leader")
	}
	future := leader.raft.GetConfiguration()
	if err := future.Error(); err != nil {
		return err
	}
	peers := future.Configuration().Servers
	if len(peers) != len(servers) {
		return fmt.Errorf("%d peers: %v", len(peers), peers)
	}
	for _, s := range servers {
		want := raft.Server{Suffrage: raft.Voter, ID: raft.ServerID(s.config.NodeID),
			Address: s.raftTransport.LocalAddr()}
		if !slices.Contains(peers, want) {
			return fmt.Errorf("%v is not in %v", want, peers)
		}
	}
	return nil
}

// knowsServers returns nil when the lists of a server have these servers under their names.
func knowsServers(s *Server, servers []*Server) error {
	s.peerLock.RLock()
	defer s.peerLock.RUnlock()
	if len(s.localPeers) != len(servers) {
		return fmt.Errorf("%s knows %d servers", s.config.NodeName, len(s.localPeers))
	}
	for _, other := range servers {
		parts := s.localPeers[other.raftTransport.LocalAddr()]
		if parts == nil || parts.ID != other.config.NodeID {
			return fmt.Errorf("%s does not know %s: %v", s.config.NodeName, other.config.NodeName, parts)
		}
	}
	return nil
}

// TestLeader_ServerComesBack stops one of three servers and starts it again, so that Serf has
// an old member beside it. The leader looks at the members in any order, more than once: the
// server stays a voter, and nothing is taken out of Raft and added again.
func TestLeader_ServerComesBack(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name             string
		newName, newAddr bool
		newID            bool // it lost its data directory
		cleanup          bool // cleanup_dead_servers of autopilot
	}{
		{name: "new name", newName: true, newAddr: true, cleanup: true},
		{name: "new name, no cleanup", newName: true, newAddr: true},
		{name: "new name, same address", newName: true, cleanup: true},
		{name: "new name, same address, no cleanup", newName: true},
		{name: "another server with the address", newName: true, newID: true, cleanup: true},
		{name: "another server with the address, no cleanup", newName: true, newID: true},
		{name: "new address", newAddr: true, cleanup: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			root := t.TempDir()
			conf := func(c *Config) {
				c.AutopilotConfig.CleanupDeadServers = tc.cleanup
				// Else Serf does not take a name from a new address in the first minute
				c.SerfConfig.MemberlistConfig.DeadNodeReclaimTime = time.Millisecond
			}
			var servers []*Server
			for i := range 3 {
				name := fmt.Sprintf("srv%d", i)
				servers = append(servers, startNamedServer(t, name, uuid.Generate(), filepath.Join(root, name), nil, conf))
			}
			TestJoin(t, servers...)
			waitForRegion(t, "three voters", func() error { return onlyVoters(servers) })

			gone := servers[0]
			if gone.IsLeader() {
				gone = servers[1]
			}
			name, id, dir, addr := gone.config.NodeName, gone.config.NodeID, gone.config.DataDir, (*net.TCPAddr)(nil)
			if !tc.newAddr {
				addr = gone.config.RPCAddr
			}
			must.NoError(t, gone.Shutdown())
			servers = slices.DeleteFunc(servers, func(s *Server) bool { return s == gone })
			waitForRegion(t, "the end of the old one", func() error {
				for _, s := range servers {
					for _, m := range s.Members() {
						if m.Tags["id"] == id && m.Status != serf.StatusFailed && m.Status != serf.StatusLeft {
							return fmt.Errorf("%s: %s is %s", s.config.NodeName, m.Name, m.Status)
						}
					}
				}
				return nil
			})
			if tc.newName {
				name += "-new"
			}
			if tc.newID {
				id, dir = uuid.Generate(), dir+"-new"
			}
			back := startNamedServer(t, name, id, dir, addr, conf)
			TestJoin(t, append(slices.Clone(servers), back)...)
			servers = append(servers, back)

			settled := func() error {
				if err := onlyVoters(servers); err != nil {
					return err
				}
				// Autopilot can take out the old name just before the leader sees the new one,
				// which it adds again then
				if got := statusOf(leaderOf(servers), name); got != serf.StatusAlive {
					return fmt.Errorf("%s is %s", name, got)
				}
				for _, s := range servers {
					if err := knowsServers(s, servers); err != nil {
						return err
					}
				}
				return nil
			}
			index, since := uint64(0), time.Now()
			waitForRegion(t, "three voters again", func() error {
				if err := settled(); err != nil {
					return err
				}
				if now := leaderOf(servers).raft.GetConfiguration().Index(); now != index {
					index, since = now, time.Now()
				}
				if time.Since(since) < 200*time.Millisecond {
					return fmt.Errorf("the Raft configuration has just changed")
				}
				return nil
			})

			// check looks at the members in all orders.
			check := func() {
				t.Helper()
				leader := leaderOf(servers)
				must.NotNil(t, leader)
				before := leader.raft.GetConfiguration().Index()
				members := leader.Members()
				for range len(members) {
					members = append(members[1:], members[0])
					for _, order := range [][]serf.Member{members, reversed(members)} {
						for _, m := range order {
							must.NoError(t, leader.reconcileMember(m))
						}
						must.NoError(t, settled())
					}
				}
				must.Eq(t, before, leader.raft.GetConfiguration().Index(), must.Sprint("Raft configuration changed"))

				known := leader.autopilotServers()[raft.ServerID(id)]
				must.NotNil(t, known)
				must.Eq(t, autopilot.NodeAlive, known.NodeStatus)
				must.Eq(t, name+".global", known.Name)
				conf, err := leader.raftConfiguration()
				must.NoError(t, err)
				for _, s := range conf.Servers {
					if s.ID == raft.ServerID(id) {
						must.Eq(t, name+".global", s.Node)
					}
				}
			}
			check()
			// Whether autopilot is there before another server gets the address is by chance
			if tc.newName && !tc.newID {
				status := serf.StatusFailed
				if tc.cleanup {
					status = serf.StatusLeft
				}
				waitForRegion(t, "the status of the old name", func() error {
					for _, m := range leaderOf(servers).Members() {
						if m.Name == gone.config.NodeName+".global" && m.Status != status {
							return fmt.Errorf("%s is %s, not %s", m.Name, m.Status, status)
						}
					}
					return nil
				})
				check()
			}

			// Another leader
			old := leaderOf(servers)
			must.NoError(t, old.raft.LeadershipTransferToServer(raft.ServerID(id), back.raftTransport.LocalAddr()).Error())
			waitForRegion(t, "the next leader", func() error {
				if !back.IsLeader() || !back.isReadyForConsistentReads() {
					return fmt.Errorf("not the leader yet")
				}
				return settled()
			})
			check()

			// Two of three are enough
			must.NoError(t, old.Shutdown())
			other := servers[0]
			if other == old {
				other = servers[1]
			}
			waitForRegion(t, "a write with two of three", func() error {
				return writeTestVariable(other, "nomad/jobs/after", "v1")
			})
		})
	}
}

// TestLeader_RenamedServerFails has three servers, of which one came back under a new name, and
// its old name has left. Then it fails. The leader keeps it in Raft, as it does one that was
// never renamed. Only autopilot, within its limits, or an operator takes it out.
func TestLeader_RenamedServerFails(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name       string
		notRenamed bool
		cleanup    bool // cleanup_dead_servers
		minQuorum  uint
		forceLeave bool
		goes       bool // it is taken out of Raft
	}{
		{name: "not renamed, no cleanup", notRenamed: true, minQuorum: 3},
		{name: "no cleanup", minQuorum: 3},
		{name: "cleanup, but min_quorum", cleanup: true, minQuorum: 3},
		{name: "cleanup", cleanup: true, goes: true},
		{name: "server force-leave", forceLeave: true, goes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			root := t.TempDir()
			conf := func(c *Config) {
				c.AutopilotConfig.CleanupDeadServers = tc.cleanup
				c.AutopilotConfig.MinQuorum = tc.minQuorum
				c.SerfConfig.MemberlistConfig.DeadNodeReclaimTime = time.Millisecond
			}
			var servers []*Server
			for i := range 3 {
				name := fmt.Sprintf("srv%d", i)
				servers = append(servers, startNamedServer(t, name, uuid.Generate(), filepath.Join(root, name), nil, conf))
			}
			TestJoin(t, servers...)
			waitForRegion(t, "three voters", func() error { return onlyVoters(servers) })
			for i, s := range servers { // the last one is not the leader
				if s.IsLeader() {
					servers[0], servers[i] = servers[i], servers[0]
				}
			}

			last := servers[2]
			name, id, dir := last.config.NodeName, last.config.NodeID, last.config.DataDir
			// The other server can miss the leave of one that it did not see fail yet
			waitStatus := func(name string, want ...serf.MemberStatus) {
				t.Helper()
				waitForRegion(t, "the status of "+name, func() error {
					if got := statusOf(servers[0], name); !slices.Contains(want, got) {
						return fmt.Errorf("%s is %s", name, got)
					}
					return nil
				})
			}
			restart := func(name string) {
				t.Helper()
				servers[2] = startNamedServer(t, name, id, dir, last.config.RPCAddr, conf)
				TestJoin(t, servers[0], servers[2])
				waitStatus(name, serf.StatusAlive)
			}
			if !tc.notRenamed {
				must.NoError(t, last.Shutdown())
				waitStatus(name, serf.StatusFailed, serf.StatusLeft)
				restart(name + "-new")
				waitForRegion(t, "three voters again", func() error { return onlyVoters(servers) })
				if tc.cleanup {
					// The leader does it with its next look at the members, once a minute
					for _, m := range servers[0].Members() {
						must.NoError(t, servers[0].reconcileMember(m))
					}
				} else {
					must.NoError(t, servers[0].RemoveFailedNode(name+".global"))
				}
				waitStatus(name, serf.StatusLeft)
				name += "-new"
				waitForRegion(t, "three voters again", func() error { return onlyVoters(servers) })
			}

			must.NoError(t, servers[2].Shutdown())
			if tc.forceLeave {
				waitStatus(name, serf.StatusFailed)
				must.NoError(t, servers[0].RemoveFailedNode(name+".global"))
			}
			if tc.goes {
				waitForRegion(t, "two voters", func() error { return onlyVoters(servers[:2]) })
				return
			}

			// Down for a moment, in which the leader looks at the members and autopilot runs
			waitStatus(name, serf.StatusFailed)
			leader := leaderOf(servers[:2])
			must.NotNil(t, leader)
			for range 5 {
				for _, m := range leader.Members() {
					must.NoError(t, leader.reconcileMember(m))
				}
				time.Sleep(100 * time.Millisecond)
			}
			must.Eq(t, serf.StatusFailed, statusOf(leader, name))
			must.True(t, slices.ContainsFunc(leader.raft.GetConfiguration().Configuration().Servers,
				func(p raft.Server) bool { return p.ID == raft.ServerID(id) }), must.Sprint("it is not in Raft any more"))

			// Another one goes down before the first is back: two of three run then.
			must.NoError(t, servers[1].Shutdown())
			servers[2] = startNamedServer(t, name, id, dir, last.config.RPCAddr, conf)
			TestJoin(t, servers[0], servers[2])
			waitForRegion(t, "a write with two of three", func() error {
				return writeTestVariable(servers[0], "nomad/jobs/after", "v1")
			})
		})
	}
}

// statusOf returns the status that a server has for the member with the name.
func statusOf(s *Server, name string) serf.MemberStatus {
	for _, m := range s.Members() {
		if m.Name == name+".global" {
			return m.Status
		}
	}
	return serf.StatusNone
}

// TestServer_PeerOfGoneMember has the cases that three servers do not reach.
func TestServer_PeerOfGoneMember(t *testing.T) {
	ci.Parallel(t)

	member := func(name, id string, port int, status serf.MemberStatus) serf.Member {
		return serf.Member{Name: name, Addr: net.IPv4(10, 0, 0, 1), Status: status, Tags: map[string]string{
			"role": "nomad", "id": id, "region": "global", "dc": "dc1", "port": fmt.Sprint(port), "build": "1.6.5"}}
	}
	peer := func(id string, port int) raft.Server {
		return raft.Server{ID: raft.ServerID(id), Address: raft.ServerAddress(fmt.Sprintf("10.0.0.1:%d", port))}
	}
	gone := member("old", "a", 1, serf.StatusLeft)
	type members = []serf.Member
	for _, tc := range []struct {
		name  string
		peers []raft.Server
		other members
		want  string
	}{
		{"it has left", []raft.Server{peer("a", 1), peer("b", 2)}, members{member("b", "b", 2, serf.StatusAlive)}, "a"},
		{"it is no peer", []raft.Server{peer("b", 2)}, nil, ""},
		{"it lives under a new name", []raft.Server{peer("a", 1)}, members{member("new", "a", 1, serf.StatusAlive)}, ""},
		{"it lives at a new address", []raft.Server{peer("a", 2)}, members{member("new", "a", 2, serf.StatusAlive)}, ""},
		{"its new address is not in Raft yet", []raft.Server{peer("a", 1)}, members{member("new", "a", 2, serf.StatusAlive)}, ""},
		{"its new name is leaving", []raft.Server{peer("a", 1)}, members{member("new", "a", 1, serf.StatusLeaving)}, ""},
		{"its new name has left too", []raft.Server{peer("a", 1)}, members{member("new", "a", 1, serf.StatusLeft)}, "a"},
		{"its new name has failed", []raft.Server{peer("a", 1)}, members{member("new", "a", 1, serf.StatusFailed)}, ""},
		{"it leaves under its new name, and the old one has failed", []raft.Server{peer("a", 2)}, members{member("older", "a", 2, serf.StatusFailed)}, ""},
		{"its new name has failed at a new address", []raft.Server{peer("a", 2)}, members{member("new", "a", 2, serf.StatusFailed)}, ""},
		{"an older ID has its address and has failed", []raft.Server{peer("z", 1)}, members{member("z", "z", 1, serf.StatusFailed)}, ""},
		{"another server with its address has failed", []raft.Server{peer("a", 1)}, members{member("b", "b", 1, serf.StatusFailed)}, "a"},
		{"another server has its address", []raft.Server{peer("b", 1)}, members{member("b", "b", 1, serf.StatusAlive)}, ""},
		{"another server gets its address", []raft.Server{peer("a", 1)}, members{member("b", "b", 1, serf.StatusAlive)}, "a"},
		{"an older ID has its address", []raft.Server{peer("z", 1)}, nil, "z"},
		{"both it and its address are peers", []raft.Server{peer("b", 1), peer("a", 2)}, nil, "a"},
		{"two live names", []raft.Server{peer("a", 2)}, members{member("new", "a", 2, serf.StatusAlive), member("new2", "a", 3, serf.StatusAlive)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{config: &Config{Region: "global"}}
			_, parts := isNomadServer(gone)
			all := append(members{gone}, tc.other...)
			for _, peers := range [][]raft.Server{tc.peers, {tc.peers[len(tc.peers)-1], tc.peers[0]}} {
				for _, order := range []members{all, reversed(all)} {
					got := ""
					if p := s.peerOfGoneMember(peers, parts, order); p != nil {
						got = string(p.ID)
					}
					must.Eq(t, tc.want, got)
				}
			}
		})
	}
}

func reversed(members []serf.Member) []serf.Member {
	out := slices.Clone(members)
	slices.Reverse(out)
	return out
}
