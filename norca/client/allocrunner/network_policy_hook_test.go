// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/netpolicy"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

type fakeNetSpec struct{ path string }

func (f fakeNetSpec) networkSpec() *drivers.NetworkIsolationSpec {
	return &drivers.NetworkIsolationSpec{Mode: drivers.NetIsolationModeGroup, Path: f.path}
}

func (f fakeNetSpec) networkStatus() *structs.AllocNetworkStatus {
	return &structs.AllocNetworkStatus{Address: "172.26.64.2", AddressIPv4: "172.26.64.2", AddressIPv6: "fd00::2"}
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
	lastReq structs.NetworkPolicyAllocRequest
}

func newFakeNetPolicyRPC() *fakeNetPolicyRPC {
	return &fakeNetPolicyRPC{pushed: make(chan struct{}, 100)}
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
	return []netip.Addr{netip.MustParseAddr("172.26.64.1")}, nil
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
	h := newNetworkPolicyHook(t.Context(), testlog.HCLogger(t), alloc, rpc, cfg, fakeNetSpec{path: "/var/run/netns/test"}, events, func() bool { return false })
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
		h.restored = func() bool { return true }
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
		h.restored = func() bool { return true }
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
		fakeNetSpec{path: "/var/run/netns/test"}, &fakeTaskEvents{}, func() bool { return false })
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
