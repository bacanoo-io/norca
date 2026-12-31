// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/pluginmanager/drivermanager"
	mockdriver "github.com/bacanoo-io/norca/norca/drivers/mock"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/loader"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/bacanoo-io/norca/norca/testutil"
)

const strayHistory = "history-a"

// strayBench is a client with VMs on its host, and with servers that a test can break. It writes
// down in which order they are asked. The servers answer a heartbeat every 10 seconds.
type strayBench struct {
	t *testing.T
	c *Client

	mu      sync.Mutex
	steps   []string
	vms     []drivers.NodeVM
	stopped []drivers.NodeVM
	allocs  map[string]*structs.Allocation

	dispenseErr, vmsErr, stopErr, rpcErr error

	// These change an answer of the servers. count is how many of the kind there were before.
	list  func(count int, resp *structs.NodeClientAllocsResponse)
	alloc func(count int, resp *structs.AllocsGetResponse)
	beat  func(count int, resp *structs.NodeUpdateResponse)

	ask  func(method string) // a question is on its way, and the bench is not locked
	stop func(ctx context.Context, vm drivers.NodeVM) error
}

func (b *strayBench) step(name string) (before int) {
	for _, step := range b.steps {
		if step == name {
			before++
		}
	}
	b.steps = append(b.steps, name)
	return before
}

// done returns the steps until now.
func (b *strayBench) done() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.steps)
}

// set changes something of the bench or an allocation of the servers while the client runs. A
// time.Sleep of the test alone does not order the change before what the client reads.
func (b *strayBench) set(change func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	change()
}

func (b *strayBench) RPC(method string, args, reply any) error {
	b.mu.Lock()
	ask := b.ask
	b.mu.Unlock()
	if ask != nil {
		ask(method)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	meta := structs.QueryMeta{Index: 100, KnownLeader: true}
	switch method {
	case "Node.GetClientAllocs":
		req := args.(*structs.NodeSpecificRequest)
		must.True(b.t, req.Consistent && !req.AllowStale)
		must.Eq(b.t, b.c.secretNodeID(), req.SecretID)
		resp := reply.(*structs.NodeClientAllocsResponse)
		resp.QueryMeta, resp.Allocs = meta, make(map[string]uint64)
		for id, alloc := range b.allocs {
			if alloc.NodeID == req.NodeID {
				resp.Allocs[id] = alloc.AllocModifyIndex
			}
		}
		if count := b.step("list"); b.list != nil {
			b.list(count, resp)
		}
	case "Alloc.GetAllocs":
		req := args.(*structs.AllocsGetRequest)
		must.True(b.t, req.Consistent && !req.AllowStale)
		must.Len(b.t, 1, req.AllocIDs) // one that is missing hides the others
		resp := reply.(*structs.AllocsGetResponse)
		resp.QueryMeta = meta
		if alloc := b.allocs[req.AllocIDs[0]]; alloc != nil {
			resp.Allocs = []*structs.Allocation{alloc.Copy()}
		}
		if count := b.step("alloc"); b.alloc != nil {
			b.alloc(count, resp)
		}
	default:
		b.t.Errorf("unexpected call of %s", method)
	}
	return b.rpcErr
}

func (m strayManager) Dispense(name string) (drivers.DriverPlugin, error) {
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	switch name {
	case "blocked":
		return nil, drivermanager.ErrDriverNotFound
	case "plain":
		return struct{ drivers.DriverPlugin }{}, m.b.dispenseErr
	}
	return strayDriver{b: m.b}, nil
}

type strayDriver struct {
	drivers.DriverPlugin
	b *strayBench
}

func (d strayDriver) NodeVMs(context.Context) ([]drivers.NodeVM, error) {
	d.b.mu.Lock()
	defer d.b.mu.Unlock()
	if d.b.vmsErr != nil {
		return nil, d.b.vmsErr
	}
	return slices.Clone(d.b.vms), nil
}

func (d strayDriver) StopStray(ctx context.Context, vm drivers.NodeVM, why string) error {
	d.b.mu.Lock()
	d.b.step("stop")
	block := d.b.stop
	d.b.mu.Unlock()
	if why == "" {
		d.b.t.Error("no reason")
	}
	if block != nil {
		if err := block(ctx, vm); err != nil {
			return err
		}
	}
	d.b.mu.Lock()
	defer d.b.mu.Unlock()
	if d.b.stopErr != nil {
		return d.b.stopErr
	}
	d.b.stopped = append(d.b.stopped, vm)
	d.b.vms = slices.DeleteFunc(d.b.vms, func(other drivers.NodeVM) bool { return other == vm })
	return nil
}

type strayCatalog struct{ loader.PluginCatalog }

func (strayCatalog) Catalog() map[string][]*base.PluginInfoResponse {
	return map[string][]*base.PluginInfoResponse{base.PluginTypeDriver: {{Name: "blocked"}, {Name: "plain"}, {Name: "vm"}}}
}

type strayManager struct {
	drivermanager.Manager
	b *strayBench
}

// strayRunner is a runner with tasks that go on until ended is closed.
type strayRunner struct {
	emptyAllocRunner
	ended, destroyed chan struct{}
}

func newStrayRunner(alloc *structs.Allocation) *strayRunner {
	return &strayRunner{emptyAllocRunner{alloc: alloc}, make(chan struct{}), make(chan struct{})}
}

func (r *strayRunner) EndedCh() <-chan struct{}   { return r.ended }
func (r *strayRunner) DestroyCh() <-chan struct{} { return r.destroyed }

func newStrayBench(t *testing.T) *strayBench {
	c := newOriginTestClient(t)
	b := &strayBench{t: t, c: c, allocs: make(map[string]*structs.Allocation)}
	c.config.RPCHandler = b
	c.config.PluginSingletonLoader = strayCatalog{}
	c.drivermanager = strayManager{b: b}
	c.registeredCh, c.serversContactedCh = make(chan struct{}), make(chan struct{})
	close(c.registeredCh)
	c.invalidAllocs = make(map[string]struct{})
	c.triggerEmitNodeEvent = make(chan *structs.NodeEvent, 8)
	c.garbageCollector = NewAllocGarbageCollector(c.logger, nil, c, &GCConfig{ParallelDestroys: 1})
	return b
}

// strayTest runs f with a client that looks for VMs without an owner as soon as f lets the time
// go on.
func strayTest(t *testing.T, f func(t *testing.T, b *strayBench)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		b := newStrayBench(t)
		c := b.c
		var tasks sync.WaitGroup
		defer func() {
			close(c.shutdownCh)
			c.garbageCollector.Stop()
			tasks.Wait()
		}()
		time.AfterFunc(time.Millisecond, func() { close(c.serversContactedCh) })
		tasks.Go(c.stopStrays)
		tasks.Go(func() {
			for {
				select {
				case <-time.After(10 * time.Second):
				case <-c.shutdownCh:
					return
				}
				b.heartbeat(func() {})
			}
		})
		f(t, b)
	})
}

// heartbeat gets an answer from the servers. It is on its way during meantime.
func (b *strayBench) heartbeat(meantime func()) {
	b.c.originLock.Lock()
	defer b.c.originLock.Unlock()
	b.mu.Lock()
	resp := structs.NodeUpdateResponse{Lineage: strayHistory}
	if count := b.step("heartbeat"); b.beat != nil {
		b.beat(count, &resp)
	}
	b.mu.Unlock()
	meantime()
	b.c.handleOriginReply(resp, structs.StateOrigin{})
}

func (b *strayBench) vm(cluster string) drivers.NodeVM {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := mock.Alloc().ID
	vm := drivers.NodeVM{AllocID: id, Task: "db", StartID: id + "/db/1", Cluster: cluster}
	b.vms = append(b.vms, vm)
	return vm
}

// serverAlloc gives the servers the allocation of the VM on this node.
func (b *strayBench) serverAlloc(vm drivers.NodeVM, status string) *structs.Allocation {
	b.mu.Lock()
	defer b.mu.Unlock()
	alloc := mock.Alloc()
	alloc.ID, alloc.NodeID, alloc.ClientStatus = vm.AllocID, b.c.NodeID(), status
	alloc.AllocModifyIndex, alloc.ModifyIndex = 50, 60
	b.allocs[alloc.ID] = alloc
	return alloc
}

func (b *strayBench) runner(alloc *structs.Allocation) *strayRunner {
	ar := newStrayRunner(alloc)
	b.c.allocLock.Lock()
	defer b.c.allocLock.Unlock()
	b.c.allocs[alloc.ID] = ar
	return ar
}

func (b *strayBench) mustStop(vms ...drivers.NodeVM) {
	b.t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	must.SliceContainsAll(b.t, vms, b.stopped)
}

func (b *strayBench) events() []*structs.NodeEvent {
	var events []*structs.NodeEvent
	for {
		select {
		case event := <-b.c.triggerEmitNodeEvent:
			events = append(events, event)
		default:
			return events
		}
	}
}

// mustBeDone checks that the client does not look again.
func (b *strayBench) mustBeDone() {
	b.t.Helper()
	b.mu.Lock()
	b.steps = nil
	b.mu.Unlock()
	time.Sleep(time.Hour)
	b.mu.Lock()
	defer b.mu.Unlock()
	must.SliceNotContains(b.t, b.steps, "list")
	must.SliceNotContains(b.t, b.steps, "stop")
}

func TestStrays_GoneAllocationIsStopped(t *testing.T) {
	strayTest(t, func(t *testing.T, b *strayBench) {
		vm := b.vm(strayHistory)
		time.Sleep(time.Minute)
		b.mustStop(vm)
		must.Eq(t, []string{"list", "alloc", "heartbeat", "list", "alloc", "stop"}, b.done()[:6])

		events := b.events()
		must.Len(t, 1, events)
		must.StrContains(t, events[0].Message, "VM of an allocation that is gone was stopped")
		must.StrContains(t, events[0].Message, vm.AllocID)
		must.Eq(t, map[string]string{"alloc_id": vm.AllocID, "task": "db",
			"reason": "the servers do not have the allocation any more"}, events[0].Details)
		b.mustBeDone()
	})
}

// The client has ended the allocation, and the servers have not heard of it or have removed it
// already.
func TestStrays_EndedAllocationIsStopped(t *testing.T) {
	strayTest(t, func(t *testing.T, b *strayBench) {
		untold, removed := b.vm(strayHistory), b.vm(strayHistory)
		alloc := b.serverAlloc(untold, structs.AllocClientStatusRunning)
		close(b.runner(alloc).ended)
		old := alloc.Copy()
		old.ID = removed.AllocID
		close(b.runner(old).ended)
		time.Sleep(time.Hour)
		b.mustStop(removed)
		b.serverAlloc(untold, structs.AllocClientStatusComplete)
		time.Sleep(2 * time.Minute)
		b.mustStop(untold, removed)
		b.mustBeDone()
	})
}

func TestStrays_TerminalAllocationIsStopped(t *testing.T) {
	for _, status := range []string{structs.AllocClientStatusComplete, structs.AllocClientStatusFailed, structs.AllocClientStatusLost} {
		for _, known := range []bool{false, true} {
			strayTest(t, func(t *testing.T, b *strayBench) {
				vm := b.vm(strayHistory)
				alloc := b.serverAlloc(vm, status)
				if status == structs.AllocClientStatusLost {
					b.set(func() { alloc.DesiredStatus = structs.AllocDesiredStatusStop })
				}
				if known {
					close(b.runner(alloc).ended)
				}
				time.Sleep(time.Minute)
				b.mustStop(vm)
				must.StrContains(t, b.events()[0].Details["reason"], status)
			})
		}
	}
}

// What the client runs is its own business, whatever the servers say of it.
func TestStrays_KnownAllocationIsLeft(t *testing.T) {
	strayTest(t, func(t *testing.T, b *strayBench) {
		running, invalid := b.vm(strayHistory), b.vm(strayHistory)
		b.runner(b.serverAlloc(running, structs.AllocClientStatusLost))
		b.c.invalidAllocsLock.Lock()
		b.c.invalidAllocs[invalid.AllocID] = struct{}{}
		b.c.invalidAllocsLock.Unlock()
		time.Sleep(time.Hour)
		b.mustStop()
		must.SliceNotContains(t, b.done(), "list") // there is nothing to ask
		must.SliceEmpty(t, b.events())
	})
}

// A runner that is destroyed stops its VM itself, and that can take long. Only what is left after
// that has no owner.
func TestStrays_RemovedAllocationIsStoppedByItsRunner(t *testing.T) {
	strayTest(t, func(t *testing.T, b *strayBench) {
		vm := b.vm(strayHistory)
		alloc := mock.Alloc()
		alloc.ID = vm.AllocID
		ar := b.runner(alloc)
		b.c.removeAlloc(alloc.ID)
		// Another collection has this one already, so the collector does not wait for it
		collected := b.vm(strayHistory)
		other := newStrayRunner(alloc)
		b.c.allocLock.Lock()
		b.c.collectRemoved(collected.AllocID, other)
		b.c.allocLock.Unlock()

		time.Sleep(time.Hour)
		b.mustStop()
		close(ar.destroyed)
		time.Sleep(2 * time.Minute)
		b.mustStop(vm)
		close(other.destroyed)
		time.Sleep(2 * time.Minute)
		b.mustStop(vm, collected)
	})
}

// The servers name the allocation, and the client does not have it yet, or has ended it and has
// not told them.
func TestStrays_AllocationOnThisNodeIsLeft(t *testing.T) {
	for _, status := range []string{structs.AllocClientStatusPending, structs.AllocClientStatusRunning, structs.AllocClientStatusUnknown} {
		for _, desired := range []string{structs.AllocDesiredStatusRun, structs.AllocDesiredStatusStop} {
			strayTest(t, func(t *testing.T, b *strayBench) {
				vm := b.vm(strayHistory)
				alloc := b.serverAlloc(vm, status)
				b.set(func() { alloc.DesiredStatus = desired })
				time.Sleep(time.Hour)
				b.mustStop()
				b.runner(alloc)
				time.Sleep(2 * time.Minute)
				b.mustStop()
				b.mustBeDone()
				must.SliceEmpty(t, b.events())
			})
		}
	}
}

// Each fault makes a good VM look as if its allocation were gone. Without the fault it is gone.
func TestStrays_NoAnswerStopsNothing(t *testing.T) {
	for name, fault := range map[string]func(b *strayBench, broken *bool){
		"error": func(b *strayBench, broken *bool) { b.rpcErr = errors.New("no leader") },
		"list of a server that is behind": func(b *strayBench, broken *bool) {
			b.list = func(_ int, resp *structs.NodeClientAllocsResponse) {
				if *broken {
					resp.LastContact = time.Second
				}
			}
		},
		"list of a server without a leader": func(b *strayBench, broken *bool) {
			b.list = func(_ int, resp *structs.NodeClientAllocsResponse) { resp.KnownLeader = !*broken }
		},
		"allocation of a server that is behind": func(b *strayBench, broken *bool) {
			b.alloc = func(_ int, resp *structs.AllocsGetResponse) {
				if *broken {
					resp.LastContact = time.Second
				}
			}
		},
		"empty state": func(b *strayBench, broken *bool) {
			b.list = func(_ int, resp *structs.NodeClientAllocsResponse) {
				if *broken {
					resp.Index = 0
				}
			}
		},
		"list without an allocation that runs here": func(b *strayBench, broken *bool) {
			b.list = func(_ int, resp *structs.NodeClientAllocsResponse) {
				if *broken {
					clear(resp.Allocs)
				}
			}
		},
		"list that is older than what runs here": func(b *strayBench, broken *bool) {
			b.list = func(_ int, resp *structs.NodeClientAllocsResponse) {
				for id := range resp.Allocs {
					if *broken {
						resp.Allocs[id]--
					}
				}
			}
		},
		"heartbeats without a history": func(b *strayBench, broken *bool) {
			b.beat = func(_ int, resp *structs.NodeUpdateResponse) {
				if *broken {
					resp.Lineage = ""
				}
			}
		},
		"client that has to resync": func(b *strayBench, broken *bool) {
			b.beat = func(_ int, resp *structs.NodeUpdateResponse) {
				if *broken {
					resp.Resync = &structs.NodeResyncReply{Lineage: strayHistory}
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			strayTest(t, func(t *testing.T, b *strayBench) {
				vm := b.vm(strayHistory)
				other := drivers.NodeVM{AllocID: mock.Alloc().ID}
				b.runner(b.serverAlloc(other, structs.AllocClientStatusRunning))
				broken := true
				b.set(func() { fault(b, &broken) })
				time.Sleep(time.Hour)
				b.mustStop()
				must.SliceEmpty(t, b.events())

				b.set(func() { broken, b.rpcErr = false, nil })
				time.Sleep(2 * time.Minute)
				b.mustStop(vm)
				b.mustBeDone()
			})
		})
	}
}

// The servers have the allocation, and some of their answers do not.
func TestStrays_OneWrongAnswerStopsNothing(t *testing.T) {
	noList := func(b *strayBench, wrong func(count int) bool) {
		b.list = func(count int, resp *structs.NodeClientAllocsResponse) {
			if wrong(count) {
				clear(resp.Allocs)
			}
		}
	}
	noAlloc := func(b *strayBench, wrong func(count int) bool) {
		b.alloc = func(count int, resp *structs.AllocsGetResponse) {
			if wrong(count) {
				resp.Allocs = nil
			}
		}
	}
	always := func(int) bool { return true }
	first := func(count int) bool { return count%2 == 0 }
	second := func(count int) bool { return count%2 == 1 }
	for name, fault := range map[string]func(b *strayBench){
		"every list":       func(b *strayBench) { noList(b, always) },
		"every allocation": func(b *strayBench) { noAlloc(b, always) },
		"first of both":    func(b *strayBench) { noList(b, first); noAlloc(b, first) },
		"second of both":   func(b *strayBench) { noList(b, second); noAlloc(b, second) },
	} {
		t.Run(name, func(t *testing.T) {
			strayTest(t, func(t *testing.T, b *strayBench) {
				b.serverAlloc(b.vm(strayHistory), structs.AllocClientStatusRunning)
				b.set(func() { fault(b) })
				time.Sleep(time.Hour)
				b.mustStop()
			})
		})
	}
}

// Another cluster can use the host with the same node ID, and servers that were made from an old
// backup do not know what ran since. The VMs are left, and the user hears of them once.
func TestStrays_OtherClusterIsLeft(t *testing.T) {
	strayTest(t, func(t *testing.T, b *strayBench) {
		other, unknown, moved := b.vm("history-b"), b.vm(""), b.vm(strayHistory)
		b.serverAlloc(other, structs.AllocClientStatusFailed) // a copy of its cluster says so
		elsewhere := b.serverAlloc(moved, structs.AllocClientStatusLost)
		b.set(func() { elsewhere.NodeID = "other-node" })
		lost := b.vm(strayHistory)
		b.serverAlloc(lost, structs.AllocClientStatusLost)
		gone := b.vm(strayHistory)
		b.set(func() { b.stopErr = errors.New("no answer") }) // so it looks more than once
		time.Sleep(10 * time.Minute)
		b.set(func() { b.stopErr = nil })
		time.Sleep(2 * time.Minute)
		b.mustStop(gone)

		events := b.events()
		must.Len(t, 2, events)
		for _, text := range []string{"VMs that this client does not know were left",
			other.AllocID + ", task db (it is of another cluster history)",
			unknown.AllocID + ", task db (its cluster is not known)",
			lost.AllocID + ", task db (its allocation is lost, but the servers did not stop it)",
			moved.AllocID + ", task db (the servers have its allocation on another node)"} {
			must.StrContains(t, events[0].Message, text)
		}
		must.StrContains(t, events[1].Message, gone.AllocID)
		b.mustBeDone()
	})
}

func TestStrays_EventNamesOnlySome(t *testing.T) {
	for _, tc := range []struct {
		vms, named int
		more       string
	}{{5, 5, ""}, {7, 5, "; and 2 more"}} {
		strayTest(t, func(t *testing.T, b *strayBench) {
			for range tc.vms {
				b.vm("history-b")
			}
			time.Sleep(time.Minute)
			events := b.events()
			must.Len(t, 1, events)
			must.Eq(t, tc.named, strings.Count(events[0].Message, "allocation "))
			must.StrHasSuffix(t, tc.more, events[0].Message)
			must.Eq(t, tc.more != "", strings.Contains(events[0].Message, "more"))
		})
	}
}

// The state of the servers is replaced while a heartbeat of before is on its way. Its answer says
// nothing about the servers that are asked in the meantime.
func TestStrays_OldHeartbeatDoesNotCount(t *testing.T) {
	b := newStrayBench(t)
	b.vm(strayHistory)
	b.beat = func(count int, resp *structs.NodeUpdateResponse) {
		if count > 0 {
			resp.Lineage = "history-b"
		}
	}
	s := &strays{c: b.c, logger: b.c.logger, left: make(map[drivers.NodeVM]string)}
	looked := make(chan bool, 1)
	b.heartbeat(func() {
		go func() {
			done, _ := s.look(t.Context())
			looked <- done
		}()
		time.Sleep(50 * time.Millisecond) // enough to ask, if it does not wait for the answer
	})
	for {
		select {
		case done := <-looked:
			must.True(t, done)
			b.mustStop()
			must.Len(t, 1, b.events())
			return
		case <-time.After(time.Millisecond):
			b.heartbeat(func() {})
		}
	}
}

// A heartbeat is answered while the first question is on its way, and then the servers get the
// state of another cluster, which they do not confirm yet. Both answers are from that state.
func TestStrays_HeartbeatDuringTheFirstQuestionDoesNotCount(t *testing.T) {
	strayTest(t, func(t *testing.T, b *strayBench) {
		b.serverAlloc(b.vm(strayHistory), structs.AllocClientStatusRunning)
		var once sync.Once
		b.set(func() {
			b.ask = func(string) {
				once.Do(func() {
					time.Sleep(12 * time.Second)
					b.set(func() {
						clear(b.allocs)
						b.beat = func(_ int, resp *structs.NodeUpdateResponse) { resp.Lineage = "" }
					})
				})
			}
		})
		time.Sleep(time.Hour)
		must.Eq(t, []string{"heartbeat", "list", "alloc"}, b.done()[:3])
		b.mustStop()
	})
}

// Guests can need minutes to shut down. The servers are asked again before the next VM is
// stopped.
func TestStrays_OldAnswerStopsNothing(t *testing.T) {
	strayTest(t, func(t *testing.T, b *strayBench) {
		var vms []drivers.NodeVM
		for range 5 {
			vms = append(vms, b.vm(strayHistory))
		}
		var answered time.Time
		b.set(func() {
			b.alloc = func(int, *structs.AllocsGetResponse) { answered = time.Now() }
			b.stop = func(context.Context, drivers.NodeVM) error {
				b.set(func() {
					if old := time.Since(answered); old > time.Minute {
						t.Errorf("the answer is %s old", old)
					}
				})
				time.Sleep(5 * time.Minute)
				return nil
			}
		})
		time.Sleep(time.Hour)
		b.mustStop(vms...)
		must.Len(t, len(vms), b.events())
		b.mustBeDone()
	})
}

// A VM that cannot be stopped does not keep the client from the others.
func TestStrays_OneThatStaysHoldsNoOtherUp(t *testing.T) {
	strayTest(t, func(t *testing.T, b *strayBench) {
		stays, others := b.vm(strayHistory), []drivers.NodeVM{b.vm(strayHistory), b.vm(strayHistory)}
		b.set(func() {
			b.stop = func(_ context.Context, vm drivers.NodeVM) error {
				if vm != stays {
					return nil
				}
				time.Sleep(5 * time.Minute)
				return errors.New("the guest does not answer")
			}
		})
		time.Sleep(24 * time.Hour)
		b.mustStop(others...)
	})
}

// The client gets the allocation while it asks.
func TestStrays_AllocationThatComesIsLeft(t *testing.T) {
	strayTest(t, func(t *testing.T, b *strayBench) {
		vm := b.vm(strayHistory)
		b.set(func() {
			b.alloc = func(count int, _ *structs.AllocsGetResponse) {
				if count == 1 { // the second answer, just before the stop
					alloc := mock.Alloc()
					alloc.ID = vm.AllocID
					b.runner(alloc)
				}
			}
		})
		time.Sleep(time.Hour)
		b.mustStop()
		b.mustBeDone()
	})
}

func TestStrays_RetriesUntilTheDriverAnswers(t *testing.T) {
	for name, fail := range map[string]func(b *strayBench, err error){
		"list":         func(b *strayBench, err error) { b.vmsErr = err },
		"stop":         func(b *strayBench, err error) { b.stopErr = err },
		"other driver": func(b *strayBench, err error) { b.dispenseErr = err },
	} {
		t.Run(name, func(t *testing.T) {
			strayTest(t, func(t *testing.T, b *strayBench) {
				vm := b.vm(strayHistory)
				b.set(func() { fail(b, errors.New("libvirt is off")) })
				time.Sleep(time.Hour)
				if name == "other driver" {
					b.mustStop(vm) // it does not wait for that one
				} else {
					b.mustStop()
					must.SliceEmpty(t, b.events())
				}
				want := []drivers.NodeVM{vm}
				if name != "stop" { // then it can have looked already
					want = append(want, b.vm(strayHistory))
				}
				b.set(func() { fail(b, nil) })
				time.Sleep(2 * time.Minute)
				b.mustStop(want...)
				must.Len(t, len(want), b.events())
				b.mustBeDone()
			})
		})
	}
}

// Many VMs give an event each, also if nobody takes them for a while.
func TestStrays_NoEventIsLost(t *testing.T) {
	strayTest(t, func(t *testing.T, b *strayBench) {
		for range 20 {
			b.vm(strayHistory)
		}
		time.Sleep(time.Minute)
		var events int
		for range 20 {
			events += len(b.events())
			time.Sleep(time.Second)
		}
		must.Eq(t, 20, events)
	})
}

// The end of the client does not wait for the end of a guest.
func TestStrays_EndsWithTheClient(t *testing.T) {
	strayTest(t, func(t *testing.T, b *strayBench) {
		b.vm(strayHistory)
		b.set(func() {
			b.stop = func(ctx context.Context, _ drivers.NodeVM) error {
				<-ctx.Done()
				return ctx.Err()
			}
		})
		time.Sleep(15 * time.Second)
		must.SliceContains(t, b.done(), "stop")
	})
	strayTest(t, func(t *testing.T, b *strayBench) { // no heartbeat was answered
		b.vm(strayHistory)
		time.Sleep(time.Second)
	})
}

// A VM with nothing that says whose it is needs no question.
func TestStrays_UnknownClusterIsLeft(t *testing.T) {
	strayTest(t, func(t *testing.T, b *strayBench) {
		b.vm("")
		b.set(func() { b.vms = append(b.vms, drivers.NodeVM{Cluster: strayHistory}) })
		time.Sleep(time.Minute)
		b.mustStop()
		must.Len(t, 1, b.events())
		must.SliceNotContains(t, b.done(), "alloc")
		b.mustBeDone()
	})
}

// Before the servers have told what runs here, the client asks for nothing.
func TestStrays_WaitsForTheAllocations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newOriginTestClient(t) // it has no drivers, so a look would panic
		c.serversContactedCh = make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.stopStrays()
		}()
		time.Sleep(time.Hour)
		close(c.shutdownCh)
		<-done
	})
}

// vmLikeDriver has the tasks of the mock driver as VMs, and one VM more.
type vmLikeDriver struct {
	drivers.DriverPlugin
	mu      sync.Mutex
	vms     []drivers.NodeVM
	stopped []drivers.NodeVM
}

func (d *vmLikeDriver) StartTask(cfg *drivers.TaskConfig) (*drivers.TaskHandle, *drivers.DriverNetwork, error) {
	d.mu.Lock()
	d.vms = append(d.vms, drivers.NodeVM{AllocID: cfg.AllocID, Task: cfg.Name, StartID: cfg.ID, Cluster: cfg.Cluster})
	d.mu.Unlock()
	return d.DriverPlugin.StartTask(cfg)
}

func (d *vmLikeDriver) NodeVMs(context.Context) ([]drivers.NodeVM, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.vms), nil
}

func (d *vmLikeDriver) StopStray(_ context.Context, vm drivers.NodeVM, _ string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopped = append(d.stopped, vm)
	return nil
}

// A client with real servers stops the VM of an allocation that they do not have, and leaves the
// one that they have just placed. A task gets the history of its cluster.
func TestStrays_RealServers(t *testing.T) {
	ci.Parallel(t)
	server, _, cleanupServer := testServer(t, func(conf *norca.Config) { conf.MinHeartbeatTTL = time.Second })
	defer cleanupServer()
	testutil.WaitForLeader(t, server.RPC)
	job := mock.Job()
	job.Constraints = nil
	group := job.TaskGroups[0]
	group.Count, group.Services, group.Networks = 1, nil, nil
	group.Tasks[0].Driver, group.Tasks[0].Services = "mock_driver", nil
	group.Tasks[0].Config = map[string]any{"run_for": "10m"}
	testutil.RegisterJob(t, server.RPC, job)
	// A cluster that never had an allocation started no VM
	index, err := server.State().LatestIndex()
	must.NoError(t, err)
	must.NoError(t, server.State().UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{mock.Alloc()}))
	meta, err := server.State().ClusterMetadata(nil)
	must.NoError(t, err)
	must.NotEq(t, "", meta.Lineage)

	stray := drivers.NodeVM{AllocID: mock.Alloc().ID, Task: "db", StartID: "old", Cluster: meta.Lineage}
	vms := &vmLikeDriver{vms: []drivers.NodeVM{stray}}
	id := loader.PluginID{Name: "mock_driver", PluginType: base.PluginTypeDriver}
	plugins, err := loader.NewPluginLoader(&loader.PluginLoaderConfig{
		Logger:            testlog.HCLogger(t),
		SupportedVersions: loader.AgentSupportedApiVersions,
		InternalPlugins: map[loader.PluginID]*loader.InternalPluginConfig{id: {
			Factory: func(ctx context.Context, logger hclog.Logger) any {
				vms.DriverPlugin = mockdriver.NewMockDriver(ctx, logger)
				return vms
			},
		}},
	})
	must.NoError(t, err)
	c, cleanup := TestClient(t, func(conf *config.Config) {
		conf.RPCHandler = server
		conf.PluginLoader = plugins
	})
	defer func() { _ = cleanup() }()

	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		node, err := server.State().NodeByID(nil, c.NodeID())
		if err != nil || node == nil {
			return fmt.Errorf("node: %v, %w", node, err)
		}
		vms.mu.Lock()
		defer vms.mu.Unlock()
		if len(vms.vms) < 2 {
			return errors.New("the job does not run")
		}
		for _, event := range node.Events {
			if strings.Contains(event.Message, stray.AllocID) {
				return nil
			}
		}
		return errors.New("no event")
	}), wait.Timeout(60*time.Second), wait.Gap(20*time.Millisecond)))

	vms.mu.Lock()
	defer vms.mu.Unlock()
	must.Eq(t, []drivers.NodeVM{stray}, vms.stopped)
	must.Eq(t, meta.Lineage, vms.vms[1].Cluster)
}

var (
	_ config.RPCHandler      = (*strayBench)(nil)
	_ interfaces.AllocRunner = (*strayRunner)(nil)
)
