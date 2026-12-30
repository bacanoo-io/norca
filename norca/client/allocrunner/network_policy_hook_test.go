// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/netpolicy"
	arstate "github.com/bacanoo-io/norca/norca/client/allocrunner/state"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

type fakeNetSpec struct {
	path    string
	created bool
	addr    string // instead of the IPv4 address
	iface   string
}

func (f fakeNetSpec) networkCreated() bool { return f.created }

func (f fakeNetSpec) networkSpec() *drivers.NetworkIsolationSpec {
	return &drivers.NetworkIsolationSpec{Mode: drivers.NetIsolationModeGroup, Path: f.path}
}

func (f fakeNetSpec) networkStatus() *structs.AllocNetworkStatus {
	addr := cmp.Or(f.addr, "172.26.64.2")
	return &structs.AllocNetworkStatus{InterfaceName: f.iface, Address: addr, AddressIPv4: addr, AddressIPv6: "fd00::2"}
}

// fakeNetPolicyRPC answers GetAllocRules from a queue; when the queue is
// empty it blocks like a blocking query until the next push.
type fakeNetPolicyRPC struct {
	mu      sync.Mutex
	queue   []*structs.NetworkPolicyAllocResponse
	last    *structs.NetworkPolicyAllocRules
	err     error
	calls   int
	pushed  chan struct{}
	inFull  bool // a query without a change takes the time that it asks for
	hang    time.Duration
	lastReq structs.NetworkPolicyAllocRequest
}

func newFakeNetPolicyRPC() *fakeNetPolicyRPC {
	return &fakeNetPolicyRPC{pushed: make(chan struct{}, 100)}
}

// lastIndex returns the index that the last query asked with.
func (f *fakeNetPolicyRPC) lastIndex() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastReq.MinQueryIndex
}

func (f *fakeNetPolicyRPC) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeNetPolicyRPC) push(index uint64, rules *structs.NetworkPolicyAllocRules) {
	f.mu.Lock()
	resp := &structs.NetworkPolicyAllocResponse{Rules: rules}
	resp.Index = index
	f.queue = append(f.queue, resp)
	f.mu.Unlock()
	f.pushed <- struct{}{}
}

func (f *fakeNetPolicyRPC) RPC(method string, args, reply interface{}) error {
	if method != "NetworkPolicy.GetAllocRules" {
		return errors.New("unexpected method " + method)
	}
	req := args.(*structs.NetworkPolicyAllocRequest)
	for {
		f.mu.Lock()
		f.calls++
		f.lastReq = *req
		if hang := f.hang; hang > 0 {
			f.mu.Unlock()
			time.Sleep(hang)
			return errors.New("timeout")
		}
		if f.err != nil {
			err := f.err
			f.mu.Unlock()
			return err
		}
		if len(f.queue) > 0 {
			resp := f.queue[0]
			f.queue = f.queue[1:]
			f.last = resp.Rules
			f.mu.Unlock()
			*reply.(*structs.NetworkPolicyAllocResponse) = *resp
			return nil
		}
		wait := 200 * time.Millisecond
		if f.inFull {
			wait = req.MaxQueryTime
		}
		f.mu.Unlock()
		select {
		case <-f.pushed:
		case <-time.After(wait):
			// Simulate the end of a blocking query.
			r := reply.(*structs.NetworkPolicyAllocResponse)
			f.mu.Lock()
			r.Rules = f.last
			f.mu.Unlock()
			r.Index = req.MinQueryIndex
			return nil
		}
	}
}

type fakeNetPolicyBackend struct {
	mu       sync.Mutex
	applied  []*netpolicy.Ruleset
	applyErr error
	counts   map[string]uint64

	target  netpolicy.Alloc // of the last Apply
	lost    bool            // the rules of the node are gone
	removed []string        // IDs of allocations

	nodeAddrsErr error
	gateways     []netip.Addr // of the network namespace of the allocation, now
	gatewaysErr  error
}

func (b *fakeNetPolicyBackend) Apply(target netpolicy.Alloc, rs *netpolicy.Ruleset) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.applyErr != nil {
		return b.applyErr
	}
	b.applied = append(b.applied, rs)
	b.target, b.lost = target, false
	return nil
}

func (b *fakeNetPolicyBackend) Applied(netpolicy.Alloc, *netpolicy.Ruleset) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.lost, nil
}

func (b *fakeNetPolicyBackend) Remove(target netpolicy.Alloc) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.removed = append(b.removed, target.ID)
	return nil
}

func (b *fakeNetPolicyBackend) ReadCounters(netpolicy.Alloc) (map[string]uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.counts, nil
}

func (b *fakeNetPolicyBackend) NodeAddrs(netpolicy.Alloc) ([]netip.Addr, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.nodeAddrsErr != nil {
		return nil, b.nodeAddrsErr
	}
	return append(slices.Clone(b.gateways), netip.MustParseAddr("172.26.64.1")), nil
}

func (b *fakeNetPolicyBackend) Gateways(netpolicy.Alloc) ([]netip.Addr, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gateways, b.gatewaysErr
}

func (b *fakeNetPolicyBackend) setGateways(addrs ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gateways = nil
	for _, addr := range addrs {
		b.gateways = append(b.gateways, netip.MustParseAddr(addr))
	}
}

func (b *fakeNetPolicyBackend) appliedRulesets() []*netpolicy.Ruleset {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]*netpolicy.Ruleset(nil), b.applied...)
}

type fakeTaskEvents struct {
	mu     sync.Mutex
	events []*structs.TaskEvent
}

func (f *fakeTaskEvents) EmitTaskEvents(e *structs.TaskEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
}

func testNetPolicyAlloc(mode string) *structs.Allocation {
	alloc := mock.Alloc()
	if mode != "" {
		alloc.Job.TaskGroups[0].Networks = structs.Networks{{Mode: mode}}
	} else {
		alloc.Job.TaskGroups[0].Networks = nil
	}
	return alloc
}

func testNetPolicyRules(enforcement string) *structs.NetworkPolicyAllocRules {
	return &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{{
		Name:      "egress",
		Namespace: structs.DefaultNamespace,
		Egress: []*structs.NetworkPolicyRule{{
			Peers: []*structs.NetworkPolicyPeer{{CIDR: []string{"10.0.0.0/8"}}},
			Ports: []string{"443/tcp"},
		}},
		Enforcement: enforcement,
	}}}
}

func newTestNetPolicyHook(t *testing.T, alloc *structs.Allocation, rpc *fakeNetPolicyRPC) (*networkPolicyHook, *fakeNetPolicyBackend, *fakeTaskEvents) {
	cfg := &config.Config{Region: "global", Node: mock.Node(), PublishAllocationMetrics: true}
	events := &fakeTaskEvents{}
	no := func() bool { return false }
	h := newNetworkPolicyHook(t.Context(), testlog.HCLogger(t), alloc, rpc, cfg, fakeNetSpec{path: "/var/run/netns/test", created: true},
		events, cstate.NewMemDB(testlog.HCLogger(t)), no, no)
	backend := &fakeNetPolicyBackend{}
	h.backend = backend
	t.Cleanup(h.stop)
	return h, backend, events
}

func TestNetworkPolicyHook_HostModeIsNoop(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeNetPolicyRPC()
	h, backend, _ := newTestNetPolicyHook(t, testNetPolicyAlloc(""), rpc)
	must.NoError(t, h.Prerun())
	must.NoError(t, h.Postrun())
	must.Eq(t, 0, rpc.calls)
	must.Len(t, 0, backend.appliedRulesets())
}

// Without policies the rules are removed once after each start: they may be
// those of a policy that was deleted while the client was down.
func TestNetworkPolicyHook_NoPolicies(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeNetPolicyRPC()
	rpc.push(5, &structs.NetworkPolicyAllocRules{})
	h, backend, _ := newTestNetPolicyHook(t, testNetPolicyAlloc("bridge"), rpc)
	must.NoError(t, h.Prerun())
	time.Sleep(300 * time.Millisecond)
	must.NoError(t, h.Postrun())
	must.Eq(t, []*netpolicy.Ruleset{nil}, backend.appliedRulesets())
}

// clientRestarted makes h the hook of an allocation whose tasks ran on while
// the client was away.
func clientRestarted(h *networkPolicyHook) {
	yes := func() bool { return true }
	h.restored, h.running, h.network = yes, yes, fakeNetSpec{path: "/var/run/netns/test"}
}

// nodeRebooted makes h the hook of an allocation whose node started anew: no
// task runs, and its network has another address.
func nodeRebooted(h *networkPolicyHook) {
	h.restored = func() bool { return true }
	h.network = fakeNetSpec{path: "/var/run/netns/test", created: true, addr: "172.26.64.9"}
}

// The rules of an allocation after the client starts again, with servers that
// do not answer at first.
func TestNetworkPolicyHook_KeptRules(t *testing.T) {
	const required = structs.NetworkPolicyEnforcementRequired
	other := func() *structs.NetworkPolicyAllocRules {
		rules := testNetPolicyRules(required)
		rules.Policies[0].Egress[0].Ports = []string{"80/tcp"}
		return rules
	}
	ingress := testNetPolicyRules(required)
	ingress.Policies[0].DefaultDeny = []string{structs.NetworkPolicyDirectionIngress}
	none := &structs.NetworkPolicyAllocRules{}

	type env struct {
		rpc     *fakeNetPolicyRPC
		h       *networkPolicyHook
		backend *fakeNetPolicyBackend
	}
	// run calls f with the hook of an allocation for which kept is stored.
	run := func(name string, kept *structs.NetworkPolicyAllocRules, f func(*testing.T, *env)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rpc := newFakeNetPolicyRPC()
				rpc.inFull = true
				rpc.setErr(errors.New("no servers"))
				h, backend, _ := newTestNetPolicyHook(t, testNetPolicyAlloc("bridge"), rpc)
				if kept != nil {
					must.NoError(t, h.store.PutNetworkPolicyRules(h.alloc.ID, &arstate.NetworkPolicyRules{Rules: kept, Index: 50}))
				}
				nodeRebooted(h)
				defer func() {
					h.stop()
					time.Sleep(time.Hour) // the last query ends
				}()
				f(t, &env{rpc, h, backend})
			})
		})
	}
	stored := func(t *testing.T, h *networkPolicyHook) *structs.NetworkPolicyAllocRules {
		kept, err := h.store.GetNetworkPolicyRules(h.alloc.ID)
		must.NoError(t, err)
		must.NotNil(t, kept)
		return kept.Rules
	}

	run("rules", ingress, func(t *testing.T, e *env) {
		began := time.Now()
		must.NoError(t, e.h.Prerun())
		must.LessEq(t, networkPolicyAskWait, time.Since(began))
		must.Len(t, 1, e.backend.appliedRulesets())
		must.NotNil(t, e.backend.appliedRulesets()[0].Ingress)
		// they go to the address that the allocation has now
		must.Eq(t, netip.MustParseAddr("172.26.64.9"), e.backend.target.Addrs[0])

		e.rpc.setErr(nil)
		e.rpc.push(60, other())
		time.Sleep(time.Minute)
		must.Len(t, 2, e.backend.appliedRulesets())
		must.Eq(t, other(), stored(t, e.h))
	})
	run("policy removed meanwhile", ingress, func(t *testing.T, e *env) {
		must.NoError(t, e.h.Prerun())
		e.rpc.setErr(nil)
		e.rpc.push(60, none)
		time.Sleep(time.Minute)
		must.Len(t, 2, e.backend.appliedRulesets())
		must.Nil(t, e.backend.appliedRulesets()[1])
		must.True(t, stored(t, e.h).Empty())
	})
	run("no policy", none, func(t *testing.T, e *env) {
		began := time.Now()
		must.NoError(t, e.h.Prerun())
		must.LessEq(t, networkPolicyAskWait, time.Since(began))
	})
	run("servers that do not answer at all", ingress, func(t *testing.T, e *env) {
		e.rpc.setErr(nil)
		e.rpc.mu.Lock()
		e.rpc.hang = time.Minute
		e.rpc.mu.Unlock()
		began := time.Now()
		must.NoError(t, e.h.Prerun())
		must.LessEq(t, networkPolicyAskWait, time.Since(began))
		must.Len(t, 1, e.backend.appliedRulesets())
	})
	run("servers that answer at once", ingress, func(t *testing.T, e *env) {
		e.rpc.setErr(nil)
		e.rpc.push(60, other())
		must.NoError(t, e.h.Prerun())
		must.Len(t, 2, e.backend.appliedRulesets()) // before the tasks start
	})
	// It has older rules than the kept ones.
	run("a server that is behind", ingress, func(t *testing.T, e *env) {
		e.rpc.setErr(nil)
		e.rpc.push(40, none)
		must.NoError(t, e.h.Prerun())
		must.Len(t, 1, e.backend.appliedRulesets())
		must.Eq(t, ingress, stored(t, e.h))
		// Later queries wait for something newer.
		time.Sleep(time.Second)
		must.Eq(t, 50, e.rpc.lastIndex())
	})
	// It waits as its tasks would, however long that takes, and does not fail:
	// nobody could replace it.
	run("not known", nil, func(t *testing.T, e *env) {
		done := make(chan error, 1)
		go func() { done <- e.h.Prerun() }()
		time.Sleep(24 * time.Hour)
		must.Eq(t, 0, len(done))
		e.rpc.setErr(nil)
		e.rpc.push(60, ingress)
		must.NoError(t, <-done)
		must.Len(t, 1, e.backend.appliedRulesets())
	})
	run("damaged", nil, func(t *testing.T, e *env) {
		e.h.store = &cstate.ErrDB{}
		done := make(chan error, 1)
		go func() { done <- e.h.Prerun() }()
		time.Sleep(time.Hour)
		must.Eq(t, 0, len(done))
		e.rpc.setErr(nil)
		e.rpc.push(60, ingress)
		must.NoError(t, <-done) // that it cannot be stored either changes nothing
		must.Len(t, 1, e.backend.appliedRulesets())
	})
	// Their rules are in the kernel, and stay.
	run("tasks that run", ingress, func(t *testing.T, e *env) {
		clientRestarted(e.h)
		must.NoError(t, e.h.Prerun())
		must.SliceEmpty(t, e.backend.appliedRulesets())
	})
	// They are restarted in the new network.
	run("tasks that ran in a lost network", ingress, func(t *testing.T, e *env) {
		e.h.running = func() bool { return true }
		must.NoError(t, e.h.Prerun())
		must.Len(t, 1, e.backend.appliedRulesets())
	})
	run("rules that cannot be enforced", ingress, func(t *testing.T, e *env) {
		e.backend.applyErr = errors.New("no nftables")
		must.ErrorContains(t, e.h.Prerun(), "no nftables")
	})
	run("best effort", testNetPolicyRules(structs.NetworkPolicyEnforcementBestEffort), func(t *testing.T, e *env) {
		e.backend.applyErr = errors.New("no nftables")
		must.NoError(t, e.h.Prerun())
		must.Len(t, 1, e.h.events.(*fakeTaskEvents).events)
	})
}

// The rules are kept when they change. A change of the peers alone, of which
// a deployment has many, is kept once in a while.
func TestNetworkPolicyHook_KeepsRules(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rpc := newFakeNetPolicyRPC()
		rpc.inFull = true
		h, _, _ := newTestNetPolicyHook(t, testNetPolicyAlloc("bridge"), rpc)
		store := &countingPolicyStore{networkPolicyStore: h.store}
		h.store = store
		rules := func(port string, peers int) *structs.NetworkPolicyAllocRules {
			rules := testNetPolicyRules(structs.NetworkPolicyEnforcementRequired)
			rules.Policies[0].Egress[0].Ports = []string{port}
			for i := range peers {
				rules.Peers = append(rules.Peers, &structs.NetworkPolicyPeerAlloc{ID: fmt.Sprint(i), Address: fmt.Sprintf("172.26.64.%d", 10+i)})
			}
			return rules
		}
		index := uint64(10)
		answer := func(r *structs.NetworkPolicyAllocRules) {
			index++
			rpc.push(index, r)
			synctest.Wait()
		}
		kept := func() *arstate.NetworkPolicyRules {
			kept, err := h.store.GetNetworkPolicyRules(h.alloc.ID)
			must.NoError(t, err)
			return kept
		}

		rpc.push(index, rules("443", 0))
		must.NoError(t, h.Prerun())
		must.Eq(t, 1, store.count())
		answer(rules("443", 0))
		must.Eq(t, 1, store.count()) // the same

		for i := range 50 {
			answer(rules("443", 1+i))
		}
		must.Eq(t, 1, store.count())
		time.Sleep(networkPolicyKeepWait + time.Second)
		must.Eq(t, 2, store.count())
		must.Eq(t, &arstate.NetworkPolicyRules{Rules: rules("443", 50), Index: index}, kept())

		answer(rules("443", 3))
		must.Eq(t, 2, store.count())
		answer(rules("80", 3)) // a changed policy
		must.Eq(t, 3, store.count())
		time.Sleep(networkPolicyKeepWait + time.Second)
		must.Eq(t, 3, store.count())

		// What could not be written is written with the next answer.
		store.setFail(true)
		answer(rules("81", 3))
		must.Eq(t, rules("80", 3), kept().Rules)
		store.setFail(false)
		time.Sleep(networkPolicyQueryWait + time.Second)
		must.Eq(t, rules("81", 3), kept().Rules)

		// The client ends in order, and the machine perhaps with it.
		answer(rules("81", 4))
		must.Eq(t, rules("81", 3), kept().Rules)
		h.Shutdown()
		must.Eq(t, rules("81", 4), kept().Rules)
		time.Sleep(time.Hour)
	})
	// An allocation that ended has no state any more.
	synctest.Test(t, func(t *testing.T) {
		rpc := newFakeNetPolicyRPC()
		rpc.inFull = true
		h, _, _ := newTestNetPolicyHook(t, testNetPolicyAlloc("bridge"), rpc)
		store := &countingPolicyStore{networkPolicyStore: h.store}
		h.store = store
		rules := testNetPolicyRules(structs.NetworkPolicyEnforcementRequired)
		rpc.push(10, rules)
		must.NoError(t, h.Prerun())
		withPeer := *rules
		withPeer.Peers = []*structs.NetworkPolicyPeerAlloc{{ID: "a", Address: "172.26.64.3"}}
		rpc.push(11, &withPeer)
		time.Sleep(time.Millisecond)
		must.NoError(t, h.Postrun())
		time.Sleep(time.Hour)
		must.Eq(t, 1, store.count())
	})
}

type countingPolicyStore struct {
	networkPolicyStore
	lock   sync.Mutex
	writes int
	fail   bool
}

func (s *countingPolicyStore) count() int {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.writes
}

func (s *countingPolicyStore) setFail(fail bool) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.fail = fail
}

func (s *countingPolicyStore) PutNetworkPolicyRules(allocID string, rules *arstate.NetworkPolicyRules, opts ...cstate.WriteOption) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.fail {
		return errors.New("disk full")
	}
	s.writes++
	return s.networkPolicyStore.PutNetworkPolicyRules(allocID, rules, opts...)
}

// A new allocation does not start before its policies are known. One that was
// restored runs already, with the rules it had.
func TestNetworkPolicyHook_UnknownPolicies(t *testing.T) {
	unknown := func(rpc *fakeNetPolicyRPC, err error) {
		rpc.mu.Lock()
		defer rpc.mu.Unlock()
		rpc.err = err
	}
	start := func(h *networkPolicyHook) chan error {
		done := make(chan error, 1)
		go func() { done <- h.Prerun() }()
		return done
	}
	// run calls f with a hook whose first queries fail.
	run := func(name string, f func(*testing.T, *fakeNetPolicyRPC, *networkPolicyHook, *fakeNetPolicyBackend)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rpc := newFakeNetPolicyRPC()
				unknown(rpc, errors.New("no servers"))
				h, backend, _ := newTestNetPolicyHook(t, testNetPolicyAlloc("bridge"), rpc)
				f(t, rpc, h, backend)
				h.stop()
				time.Sleep(time.Minute) // the last query ends
			})
		})
	}

	run("new", func(t *testing.T, rpc *fakeNetPolicyRPC, h *networkPolicyHook, backend *fakeNetPolicyBackend) {
		done := start(h)
		time.Sleep(time.Minute)
		must.Eq(t, 0, len(done))
		must.SliceEmpty(t, backend.appliedRulesets())
		rpc.push(10, testNetPolicyRules(structs.NetworkPolicyEnforcementRequired))
		unknown(rpc, nil)
		must.NoError(t, <-done)
		must.Len(t, 1, backend.appliedRulesets())
		must.Len(t, 1, h.events.(*fakeTaskEvents).events)
	})
	run("never known", func(t *testing.T, _ *fakeNetPolicyRPC, h *networkPolicyHook, _ *fakeNetPolicyBackend) {
		began := time.Now()
		must.ErrorContains(t, h.Prerun(), "no servers")
		must.Between(t, 3*time.Minute, time.Since(began), 5*time.Minute)
	})
	run("stopped", func(t *testing.T, _ *fakeNetPolicyRPC, h *networkPolicyHook, _ *fakeNetPolicyBackend) {
		done := start(h)
		time.Sleep(time.Second)
		h.PreKill()
		must.ErrorIs(t, <-done, context.Canceled)
	})
	run("restored", func(t *testing.T, rpc *fakeNetPolicyRPC, h *networkPolicyHook, backend *fakeNetPolicyBackend) {
		clientRestarted(h)
		began := time.Now()
		must.NoError(t, h.Prerun())
		must.Eq(t, 0, time.Since(began))
		rpc.push(10, testNetPolicyRules(structs.NetworkPolicyEnforcementRequired))
		unknown(rpc, nil)
		time.Sleep(time.Minute)
		must.Len(t, 1, backend.appliedRulesets())
	})
	// A server that is behind does not know the allocation, and so not that it
	// has policies.
	run("server behind", func(t *testing.T, rpc *fakeNetPolicyRPC, h *networkPolicyHook, backend *fakeNetPolicyBackend) {
		unknown(rpc, nil)
		h.alloc.CreateIndex = 100
		rpc.push(90, &structs.NetworkPolicyAllocRules{})
		rpc.push(100, testNetPolicyRules(structs.NetworkPolicyEnforcementRequired))
		must.NoError(t, h.Prerun())
		must.Len(t, 1, backend.appliedRulesets())
		must.NotNil(t, backend.appliedRulesets()[0])
	})
	// It must not cost a running allocation its rules.
	run("restored, server behind", func(t *testing.T, rpc *fakeNetPolicyRPC, h *networkPolicyHook, backend *fakeNetPolicyBackend) {
		clientRestarted(h)
		unknown(rpc, nil)
		h.alloc.CreateIndex = 100
		rpc.push(1, &structs.NetworkPolicyAllocRules{})
		must.NoError(t, h.Prerun())
		must.SliceEmpty(t, backend.appliedRulesets())
		rpc.push(100, testNetPolicyRules(structs.NetworkPolicyEnforcementRequired))
		time.Sleep(time.Minute)
		must.Len(t, 1, backend.appliedRulesets())
		must.NotNil(t, backend.appliedRulesets()[0])
	})
}

// Rules that could not be written are tried again, without a change of the
// policies.
func TestNetworkPolicyHook_TriesAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rpc := newFakeNetPolicyRPC()
		rpc.inFull = true
		rpc.push(10, testNetPolicyRules(structs.NetworkPolicyEnforcementRequired))
		h, backend, events := newTestNetPolicyHook(t, testNetPolicyAlloc("bridge"), rpc)
		must.NoError(t, h.Prerun())
		must.Len(t, 1, backend.appliedRulesets())
		fail := func(apply, nodeAddrs error) {
			backend.mu.Lock()
			defer backend.mu.Unlock()
			backend.applyErr, backend.nodeAddrsErr = apply, nodeAddrs
		}

		for i, fails := range [][2]error{{errors.New("busy"), nil}, {nil, errors.New("busy")}} {
			fail(fails[0], fails[1])
			rules := testNetPolicyRules(structs.NetworkPolicyEnforcementRequired)
			rules.Policies[0].Egress[0].Ports = []string{fmt.Sprint(444 + i)}
			rpc.push(uint64(11+i), rules)
			time.Sleep(time.Minute)
			must.Len(t, 1+i, backend.appliedRulesets())
			must.Len(t, 1+i, events.events)
			fail(nil, nil)
			time.Sleep(time.Minute)
			must.Len(t, 2+i, backend.appliedRulesets())
		}

		// Also when the first try failed.
		rpc = newFakeNetPolicyRPC()
		rpc.inFull = true
		rpc.push(10, testNetPolicyRules(structs.NetworkPolicyEnforcementBestEffort))
		best, backend, _ := newTestNetPolicyHook(t, testNetPolicyAlloc("bridge"), rpc)
		backend.applyErr = errors.New("busy")
		must.NoError(t, best.Prerun())
		backend.mu.Lock()
		backend.applyErr = nil
		backend.mu.Unlock()
		time.Sleep(time.Minute)
		must.Len(t, 1, backend.appliedRulesets())

		h.stop()
		best.stop()
		time.Sleep(time.Hour) // the last queries end
	})
}

func TestNetworkPolicyHook_ApplyAndFollow(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeNetPolicyRPC()
	rpc.push(10, testNetPolicyRules(structs.NetworkPolicyEnforcementRequired))
	alloc := testNetPolicyAlloc("bridge")
	h, backend, _ := newTestNetPolicyHook(t, alloc, rpc)

	must.NoError(t, h.Prerun())
	applied := backend.appliedRulesets()
	must.Len(t, 1, applied)
	must.NotNil(t, applied[0].Egress)
	must.Nil(t, applied[0].Ingress)
	rpc.mu.Lock()
	must.Eq(t, alloc.ID, rpc.lastReq.AllocID)
	rpc.mu.Unlock()

	// The same rules are not applied again.
	rpc.push(11, testNetPolicyRules(structs.NetworkPolicyEnforcementRequired))
	// Removing the policy removes the table.
	rpc.push(12, &structs.NetworkPolicyAllocRules{})
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		return len(backend.appliedRulesets()) == 2
	}), wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond)))
	must.Nil(t, backend.appliedRulesets()[1])

	// The blocking query continues from the last index.
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		rpc.mu.Lock()
		defer rpc.mu.Unlock()
		return rpc.lastReq.MinQueryIndex == 12
	}), wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond)))

	must.NoError(t, h.Postrun())
}

// The part of the rules that is in the network namespace of the node goes by
// the addresses of the allocation, comes back when it is lost, and goes with
// the allocation.
func TestNetworkPolicyHook_RulesOfTheNode(t *testing.T) {
	ci.Parallel(t)

	rules := testNetPolicyRules(structs.NetworkPolicyEnforcementRequired)
	rules.Policies[0].DefaultDeny = []string{structs.NetworkPolicyDirectionIngress}
	rpc := newFakeNetPolicyRPC()
	rpc.push(10, rules)
	alloc := testNetPolicyAlloc("bridge")
	h, backend, _ := newTestNetPolicyHook(t, alloc, rpc)
	must.NoError(t, h.Prerun())
	must.Eq(t, netpolicy.Alloc{
		ID:     alloc.ID,
		NSPath: "/var/run/netns/test",
		Addrs:  []netip.Addr{netip.MustParseAddr("172.26.64.2"), netip.MustParseAddr("fd00::2")},
	}, backend.target)

	backend.mu.Lock()
	backend.lost = true
	backend.mu.Unlock()
	rpc.push(10, rules) // the end of a blocking query without a change
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		return len(backend.appliedRulesets()) == 2
	}), wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond)))

	h.Shutdown() // the client stops, the allocation runs on
	must.SliceEmpty(t, backend.removed)
	must.NoError(t, h.Destroy()) // also without Postrun
	must.Eq(t, []string{alloc.ID}, backend.removed)
}

func TestNetworkPolicyHook_ApplyFailure(t *testing.T) {
	ci.Parallel(t)

	// Required enforcement fails the allocation.
	rpc := newFakeNetPolicyRPC()
	rpc.push(10, testNetPolicyRules(structs.NetworkPolicyEnforcementRequired))
	h, backend, events := newTestNetPolicyHook(t, testNetPolicyAlloc("bridge"), rpc)
	backend.applyErr = errors.New("no nftables")
	must.ErrorContains(t, h.Prerun(), "no nftables")
	must.Len(t, 1, events.events)
	must.Eq(t, TaskNetworkPolicyNotEnforced, events.events[0].Type)

	// Best effort only warns.
	rpc = newFakeNetPolicyRPC()
	rpc.push(10, testNetPolicyRules(structs.NetworkPolicyEnforcementBestEffort))
	h, backend, events = newTestNetPolicyHook(t, testNetPolicyAlloc("bridge"), rpc)
	backend.applyErr = errors.New("no nftables")
	must.NoError(t, h.Prerun())
	must.Len(t, 1, events.events)
	must.NoError(t, h.Postrun())
}

// testNetPolicyVMAlloc returns an allocation with a VM beside another task.
func testNetPolicyVMAlloc(mode string) *structs.Allocation {
	alloc := testNetPolicyAlloc(mode)
	tg := alloc.Job.TaskGroups[0]
	vm := tg.Tasks[0].Copy()
	vm.Name, vm.Driver = "vm", "vm"
	tg.Tasks = append(tg.Tasks, vm)
	return alloc
}

// The rules hold for the traffic of a VM, which the network namespace forwards in
// the way of its network mode.
func TestNetworkPolicyHook_ForwardOfVM(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name  string
		alloc *structs.Allocation
		want  netpolicy.Forward
	}{
		{"VM, bridge", testNetPolicyVMAlloc("bridge"), netpolicy.ForwardRouted},
		{"VM, network of the operator", testNetPolicyVMAlloc("cni/vlan20"), netpolicy.ForwardBridged},
		{"no VM, bridge", testNetPolicyAlloc("bridge"), netpolicy.ForwardNone},
		{"no VM, network of the operator", testNetPolicyAlloc("cni/vlan20"), netpolicy.ForwardNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rpc := newFakeNetPolicyRPC()
			rpc.push(10, testNetPolicyRules(structs.NetworkPolicyEnforcementRequired))
			h, backend, _ := newTestNetPolicyHook(t, tc.alloc, rpc)
			h.network = fakeNetSpec{path: "/var/run/netns/test", created: true, iface: "eth0"}
			must.NoError(t, h.Prerun())
			must.Eq(t, tc.want, backend.appliedRulesets()[0].Forward)
			must.Eq(t, "eth0", backend.target.AllocInterface)
		})
	}
}

// A VM does not start if the policies that select it cannot be enforced, also if
// they are best effort: its traffic would pass all of them. For the other drivers
// see TestNetworkPolicyHook_ApplyFailure.
func TestNetworkPolicyHook_VMNeverWithoutRules(t *testing.T) {
	const bestEffort = structs.NetworkPolicyEnforcementBestEffort
	noNftables := errors.New("no nftables")
	run := func(name string, alloc *structs.Allocation, rules *structs.NetworkPolicyAllocRules, f func(*testing.T, *networkPolicyHook, *fakeNetPolicyBackend)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				t.Cleanup(func() { time.Sleep(time.Hour) }) // the last query ends
				rpc := newFakeNetPolicyRPC()
				rpc.inFull = true
				rpc.push(10, rules)
				h, backend, _ := newTestNetPolicyHook(t, alloc, rpc)
				f(t, h, backend)
			})
		})
	}

	run("VM", testNetPolicyVMAlloc("bridge"), testNetPolicyRules(bestEffort), func(t *testing.T, h *networkPolicyHook, b *fakeNetPolicyBackend) {
		b.applyErr = noNftables
		must.ErrorContains(t, h.Prerun(), "no nftables")
		must.Len(t, 1, h.events.(*fakeTaskEvents).events)
	})
	run("VM, addresses of the node not known", testNetPolicyVMAlloc("cni/vlan20"), testNetPolicyRules(bestEffort), func(t *testing.T, h *networkPolicyHook, b *fakeNetPolicyBackend) {
		b.nodeAddrsErr = errors.New("interrupted")
		must.ErrorContains(t, h.Prerun(), "interrupted")
	})
	run("VM, last known rules after a restart of the node", testNetPolicyVMAlloc("bridge"), testNetPolicyRules(bestEffort), func(t *testing.T, h *networkPolicyHook, b *fakeNetPolicyBackend) {
		must.NoError(t, h.store.PutNetworkPolicyRules(h.alloc.ID, &arstate.NetworkPolicyRules{Rules: testNetPolicyRules(bestEffort), Index: 5}))
		nodeRebooted(h)
		b.applyErr = noNftables
		must.ErrorContains(t, h.Prerun(), "no nftables")
	})
	run("another driver", testNetPolicyAlloc("bridge"), testNetPolicyRules(bestEffort), func(t *testing.T, h *networkPolicyHook, b *fakeNetPolicyBackend) {
		b.applyErr = noNftables
		must.NoError(t, h.Prerun())
	})
	run("VM without a policy", testNetPolicyVMAlloc("bridge"), &structs.NetworkPolicyAllocRules{}, func(t *testing.T, h *networkPolicyHook, b *fakeNetPolicyBackend) {
		b.applyErr = noNftables
		must.NoError(t, h.Prerun())
	})
	// After the start they can be gone, so a policy that comes later would refuse the
	// health checks of the node for good.
	run("VM without a policy, gateways not known", testNetPolicyVMAlloc("cni/vlan20"), &structs.NetworkPolicyAllocRules{}, func(t *testing.T, h *networkPolicyHook, b *fakeNetPolicyBackend) {
		b.gatewaysErr = errors.New("interrupted")
		must.ErrorContains(t, h.Prerun(), "interrupted")
	})
	run("another driver, gateways not known", testNetPolicyAlloc("cni/vlan20"), testNetPolicyRules(bestEffort), func(t *testing.T, h *networkPolicyHook, b *fakeNetPolicyBackend) {
		b.gatewaysErr = errors.New("interrupted")
		must.NoError(t, h.Prerun())
	})
	run("VM that ran on, gateways not known", testNetPolicyVMAlloc("cni/vlan20"), testNetPolicyRules(bestEffort), func(t *testing.T, h *networkPolicyHook, b *fakeNetPolicyBackend) {
		gateway := netip.MustParseAddr("10.20.0.1")
		must.NoError(t, h.store.PutNetworkPolicyRules(h.alloc.ID, &arstate.NetworkPolicyRules{Rules: testNetPolicyRules(bestEffort), Index: 5, NodeAddrs: []netip.Addr{gateway}}))
		clientRestarted(h)
		b.gatewaysErr = errors.New("interrupted")
		must.NoError(t, h.Prerun())
		must.Eq(t, []netip.Addr{gateway}, h.gateways)
	})
	// It has the rules from before, and is no reason to end the VM. They are tried
	// again.
	run("VM that ran on while the client was away", testNetPolicyVMAlloc("bridge"), testNetPolicyRules(bestEffort), func(t *testing.T, h *networkPolicyHook, b *fakeNetPolicyBackend) {
		clientRestarted(h)
		b.applyErr = noNftables
		must.NoError(t, h.Prerun())
		b.mu.Lock()
		b.applyErr = nil
		b.mu.Unlock()
		time.Sleep(time.Minute)
		must.Len(t, 1, b.appliedRulesets())
	})
}

// The rules have to hold at each start of a VM, not only at the first one of the
// allocation.
func TestNetworkPolicyHook_BeforeVMStart(t *testing.T) {
	const bestEffort = structs.NetworkPolicyEnforcementBestEffort
	noNftables := errors.New("no nftables")
	rules := testNetPolicyRules(bestEffort)
	others := testNetPolicyRules(bestEffort)
	others.Policies[0].Egress[0].Ports = []string{"80/tcp"}

	type env struct {
		*networkPolicyHook
		rpc     *fakeNetPolicyRPC
		backend *fakeNetPolicyBackend
	}
	setErr := func(e *env, err error) {
		e.backend.mu.Lock()
		defer e.backend.mu.Unlock()
		e.backend.applyErr = err
	}
	refused := func(t *testing.T, e *env, text string) {
		t.Helper()
		must.ErrorContains(t, e.beforeVMStart(), text)
	}
	lastPort := func(t *testing.T, e *env) uint16 {
		t.Helper()
		applied := e.backend.appliedRulesets()
		must.SliceNotEmpty(t, applied)
		return applied[len(applied)-1].Egress.Allow[0].Ports[0].From
	}
	run := func(name string, first *structs.NetworkPolicyAllocRules, f func(*testing.T, *env)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				t.Cleanup(func() { time.Sleep(time.Hour) }) // the last query ends
				rpc := newFakeNetPolicyRPC()
				rpc.inFull = true
				if first != nil {
					rpc.push(10, first)
				}
				h, backend, _ := newTestNetPolicyHook(t, testNetPolicyVMAlloc("bridge"), rpc)
				f(t, &env{h, rpc, backend})
			})
		})
	}

	run("the rules are there", rules, func(t *testing.T, e *env) {
		must.NoError(t, e.Prerun())
		must.NoError(t, e.beforeVMStart())
		must.Len(t, 1, e.backend.appliedRulesets())
	})
	run("newer rules could not be written", rules, func(t *testing.T, e *env) {
		must.NoError(t, e.Prerun())
		setErr(e, noNftables)
		e.rpc.push(11, others)
		synctest.Wait()
		refused(t, e, "no nftables")
		setErr(e, nil)
		must.NoError(t, e.beforeVMStart()) // does not wait for the next try
		must.Eq(t, 80, lastPort(t, e))
	})
	run("the first policy could not be written", &structs.NetworkPolicyAllocRules{}, func(t *testing.T, e *env) {
		must.NoError(t, e.Prerun())
		setErr(e, noNftables)
		must.NoError(t, e.beforeVMStart())
		e.rpc.push(11, rules)
		synctest.Wait()
		refused(t, e, "no nftables")
	})
	run("somebody removed the rules", rules, func(t *testing.T, e *env) {
		must.NoError(t, e.Prerun())
		e.backend.mu.Lock()
		e.backend.lost = true
		e.backend.mu.Unlock()
		must.NoError(t, e.beforeVMStart())
		must.Len(t, 2, e.backend.appliedRulesets())
	})
	run("no policy", &structs.NetworkPolicyAllocRules{}, func(t *testing.T, e *env) {
		setErr(e, noNftables)
		must.NoError(t, e.Prerun())
		must.NoError(t, e.beforeVMStart())
	})
	run("another task ran on while the client was away, and the VM did not", rules, func(t *testing.T, e *env) {
		clientRestarted(e.networkPolicyHook)
		setErr(e, noNftables)
		must.NoError(t, e.Prerun())
		refused(t, e, "no nftables")
		setErr(e, nil)
		must.NoError(t, e.beforeVMStart())
	})
	// The rules that the tasks ran on with stay until the servers answer. A VM that
	// starts gets the last known ones.
	run("the servers are away after a restart of the client", nil, func(t *testing.T, e *env) {
		must.NoError(t, e.store.PutNetworkPolicyRules(e.alloc.ID, &arstate.NetworkPolicyRules{Rules: others, Index: 5}))
		clientRestarted(e.networkPolicyHook)
		e.rpc.setErr(errors.New("no servers"))
		must.NoError(t, e.Prerun())
		must.Len(t, 0, e.backend.appliedRulesets())
		must.NoError(t, e.beforeVMStart())
		must.Eq(t, 80, lastPort(t, e))
	})
	run("the rules are not known", nil, func(t *testing.T, e *env) {
		clientRestarted(e.networkPolicyHook)
		e.rpc.setErr(errors.New("no servers"))
		must.NoError(t, e.Prerun())
		refused(t, e, "not known")
	})
	run("host network", nil, func(t *testing.T, e *env) {
		e.alloc = testNetPolicyVMAlloc("")
		must.NoError(t, e.Prerun())
		must.NoError(t, e.beforeVMStart())
		must.Len(t, 0, e.backend.appliedRulesets())
	})
}

// With a card in a network of the operator the runtime takes the default route off
// the interface of the allocation, so later nobody can read there where the health
// checks of the node come from. What was found before the first start is used.
func TestNetworkPolicyHook_KeepsNodeAddrsOfVM(t *testing.T) {
	rules := func(port string) *structs.NetworkPolicyAllocRules {
		return &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{{
			Name: "ingress", Namespace: structs.DefaultNamespace,
			Ingress: []*structs.NetworkPolicyRule{{Ports: []string{port}}},
		}}}
	}
	none := &structs.NetworkPolicyAllocRules{}
	addrs := func(s ...string) []netip.Addr {
		var out []netip.Addr
		for _, a := range s {
			out = append(out, netip.MustParseAddr(a))
		}
		return out
	}

	// client is a client with an allocation, on a node whose state is in store.
	type client struct {
		*networkPolicyHook
		rpc     *fakeNetPolicyRPC
		backend *fakeNetPolicyBackend
	}
	start := func(t *testing.T, alloc *structs.Allocation, store networkPolicyStore, first *structs.NetworkPolicyAllocRules, gateway string, change func(*networkPolicyHook)) *client {
		rpc := newFakeNetPolicyRPC()
		rpc.inFull = true
		rpc.push(10, first)
		h, backend, _ := newTestNetPolicyHook(t, alloc, rpc)
		if store != nil {
			h.store = store
		}
		if gateway != "" {
			backend.setGateways(gateway)
		}
		if change != nil {
			change(h)
		}
		must.NoError(t, h.Prerun())
		return &client{h, rpc, backend}
	}
	allowed := func(t *testing.T, c *client) []netip.Addr {
		applied := c.backend.appliedRulesets()
		must.SliceNotEmpty(t, applied)
		must.NotNil(t, applied[len(applied)-1])
		return applied[len(applied)-1].Ingress.NodeAddrs
	}

	synctest.Test(t, func(t *testing.T) {
		t.Cleanup(func() { time.Sleep(time.Hour) }) // the last queries end
		alloc := testNetPolicyVMAlloc("cni/vlan20")

		// No policy selects the VM when it starts.
		c := start(t, alloc, nil, none, "10.20.0.1", nil)
		store := c.store
		c.backend.setGateways() // the VM has its card
		c.rpc.push(11, rules("443"))
		synctest.Wait()
		must.Eq(t, addrs("172.26.64.1", "10.20.0.1"), allowed(t, c))
		c.Shutdown()

		// The client starts again, and the VM ran on.
		c = start(t, alloc, store, rules("80"), "", clientRestarted)
		must.Eq(t, addrs("172.26.64.1", "10.20.0.1"), allowed(t, c))
		c.Shutdown()

		// The node starts again: the network is another one. The rules are the same,
		// and the new address is stored all the same.
		c = start(t, alloc, store, rules("80"), "10.21.0.1", nodeRebooted)
		must.Eq(t, addrs("10.21.0.1", "172.26.64.1"), allowed(t, c))
		c.Shutdown()
		c = start(t, alloc, store, rules("80"), "", clientRestarted)
		must.Eq(t, addrs("172.26.64.1", "10.21.0.1"), allowed(t, c))
		c.Shutdown()
	})
	// The rules of the other drivers follow the namespace, as they always did.
	synctest.Test(t, func(t *testing.T) {
		t.Cleanup(func() { time.Sleep(time.Hour) })
		c := start(t, testNetPolicyAlloc("cni/vlan20"), nil, rules("443"), "10.20.0.1", nil)
		must.Eq(t, addrs("10.20.0.1", "172.26.64.1"), allowed(t, c))
		c.backend.setGateways()
		c.rpc.push(11, rules("80"))
		synctest.Wait()
		must.Eq(t, addrs("172.26.64.1"), allowed(t, c))
		kept, err := c.store.GetNetworkPolicyRules(c.alloc.ID)
		must.NoError(t, err)
		must.SliceEmpty(t, kept.NodeAddrs)
		c.Shutdown()
	})
}

func TestNetworkPolicyHook_Counters(t *testing.T) {
	ci.Parallel(t)

	rpc := newFakeNetPolicyRPC()
	rpc.push(10, testNetPolicyRules(structs.NetworkPolicyEnforcementRequired))
	h, backend, _ := newTestNetPolicyHook(t, testNetPolicyAlloc("bridge"), rpc)
	must.NoError(t, h.Prerun())

	backend.mu.Lock()
	backend.counts = map[string]uint64{"egress_default": 7}
	backend.mu.Unlock()
	h.emitCounters(h.target())
	h.mu.Lock()
	must.Eq(t, uint64(7), h.counts["egress_default"])
	h.mu.Unlock()
	must.NoError(t, h.Postrun())
}

// blockingNetPolicyRPC answers like a real blocking query: it only returns
// when it is released (the real wait is up to five minutes), and it cannot be
// cancelled, because the RPC interface has no context.
type blockingNetPolicyRPC struct {
	release chan struct{}
	started chan struct{}
}

func (b *blockingNetPolicyRPC) RPC(method string, args, reply interface{}) error {
	req := args.(*structs.NetworkPolicyAllocRequest)
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-b.release
	r := reply.(*structs.NetworkPolicyAllocResponse)
	r.Rules = nil
	r.Index = req.MinQueryIndex
	return nil
}

// TestNetworkPolicyHook_StopDoesNotWaitForTheBlockingQuery: stopping the hook
// is part of killing the allocation (PreKill runs before the tasks are killed,
// Postrun and Destroy follow), so it must not wait for a blocking query that
// takes minutes to end. Before this was fixed, stopping a job with a
// bridge-mode allocation left its tasks running for up to five minutes.
func TestNetworkPolicyHook_StopDoesNotWaitForTheBlockingQuery(t *testing.T) {
	ci.Parallel(t)

	rpc := &blockingNetPolicyRPC{release: make(chan struct{}), started: make(chan struct{}, 1)}
	// The query is released at the end of the test, not before.
	t.Cleanup(func() { close(rpc.release) })

	cfg := &config.Config{Region: "global", Node: mock.Node()}
	h := newNetworkPolicyHook(t.Context(), testlog.HCLogger(t), testNetPolicyAlloc("bridge"), rpc, cfg,
		fakeNetSpec{path: "/var/run/netns/test"}, &fakeTaskEvents{}, cstate.NewMemDB(testlog.HCLogger(t)),
		func() bool { return false }, func() bool { return false })
	h.backend = &fakeNetPolicyBackend{}

	// The first fetch of Prerun blocks too in this fake: run it in the
	// background and wait for the watch to be in its blocking query.
	prerun := make(chan error, 1)
	go func() { prerun <- h.Prerun() }()
	select {
	case <-rpc.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the rules were not requested")
	}
	rpc.release <- struct{}{} // the first query of Prerun returns
	must.NoError(t, <-prerun)
	select {
	case <-rpc.started: // the watch is now blocked in its query
	case <-time.After(5 * time.Second):
		t.Fatal("the watch did not start its blocking query")
	}

	for name, stop := range map[string]func(){
		"PreKill":  h.PreKill,
		"Shutdown": h.Shutdown,
	} {
		t.Run(name, func(t *testing.T) {
			done := make(chan struct{})
			go func() { stop(); close(done) }()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatalf("%s waited for the blocking query of the rules", name)
			}
		})
	}
}

// The allocation is updated at any time, also before its first rules are there
// and while the hook ends. The race detector watches.
func TestNetworkPolicyHook_UpdateMeanwhile(t *testing.T) {
	ci.Parallel(t)
	rpc := newFakeNetPolicyRPC()
	rpc.push(10, testNetPolicyRules(structs.NetworkPolicyEnforcementRequired))
	alloc := testNetPolicyAlloc("bridge")
	h, _, _ := newTestNetPolicyHook(t, alloc, rpc)
	h.restored = func() bool { return true }

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() {
		for ctx.Err() == nil {
			_ = h.Update(&interfaces.RunnerUpdateRequest{Alloc: alloc.Copy()})
		}
	})
	defer wg.Wait()
	defer cancel()

	must.NoError(t, h.Prerun())
	h.stop()
	h.remove()
}
