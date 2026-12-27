// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package nsd

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-set"
	"github.com/shoenig/test"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockCheckWatcher struct {
	lock sync.Mutex

	watchCalls   int
	unWatchCalls int
}

func (cw *mockCheckWatcher) Run(_ context.Context) {
	// Run runs async; just assume it ran
}

func (cw *mockCheckWatcher) Watch(_, _, _ string, _ *structs.ServiceCheck, _ serviceregistration.WorkloadRestarter) {
	cw.lock.Lock()
	defer cw.lock.Unlock()
	cw.watchCalls++
}

func (cw *mockCheckWatcher) Unwatch(_ string) {
	cw.lock.Lock()
	defer cw.lock.Unlock()
	cw.unWatchCalls++
}

func (cw *mockCheckWatcher) assert(t *testing.T, watchCalls, unWatchCalls int) {
	cw.lock.Lock()
	defer cw.lock.Unlock()
	test.Eq(t, watchCalls, cw.watchCalls, test.Sprintf("expected %d Watch() calls but got %d", watchCalls, cw.watchCalls))
	test.Eq(t, unWatchCalls, cw.unWatchCalls, test.Sprintf("expected %d Unwatch() calls but got %d", unWatchCalls, cw.unWatchCalls))
}

func TestServiceRegistrationHandler_RegisterWorkload(t *testing.T) {
	testCases := []struct {
		name                 string
		inputCfg             *ServiceRegistrationHandlerCfg
		inputWorkload        *serviceregistration.WorkloadServices
		expectedRPCs         map[string]int
		expectedError        error
		expWatch, expUnWatch int
	}{
		{
			name: "registration disabled",
			inputCfg: &ServiceRegistrationHandlerCfg{
				Enabled:      false,
				CheckWatcher: new(mockCheckWatcher),
			},
			inputWorkload: mockWorkload(),
			expectedRPCs:  map[string]int{},
			expectedError: errors.New(`service registration provider "nomad" not enabled`),
			expWatch:      0,
			expUnWatch:    0,
		},
		{
			name: "registration enabled",
			inputCfg: &ServiceRegistrationHandlerCfg{
				Enabled:      true,
				CheckWatcher: new(mockCheckWatcher),
			},
			inputWorkload: mockWorkload(),
			expectedRPCs:  map[string]int{structs.ServiceRegistrationUpsertRPCMethod: 1},
			expectedError: nil,
			expWatch:      1,
			expUnWatch:    0,
		},
	}

	// Create a logger we can use for all tests.
	log := hclog.NewNullLogger()

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {

			// Add the mock RPC functionality.
			mockRPC := mockRPC{callCounts: map[string]int{}}
			tc.inputCfg.RPCFn = mockRPC.RPC

			// Create the handler and run the tests.
			h := NewServiceRegistrationHandler(log, tc.inputCfg)

			actualErr := h.RegisterWorkload(tc.inputWorkload)
			require.Equal(t, tc.expectedError, actualErr)
			require.Equal(t, tc.expectedRPCs, mockRPC.calls())
			tc.inputCfg.CheckWatcher.(*mockCheckWatcher).assert(t, tc.expWatch, tc.expUnWatch)
		})
	}
}

func TestServiceRegistrationHandler_RemoveWorkload(t *testing.T) {
	testCases := []struct {
		name                 string
		inputCfg             *ServiceRegistrationHandlerCfg
		inputWorkload        *serviceregistration.WorkloadServices
		expectedRPCs         map[string]int
		expectedError        error
		expWatch, expUnWatch int
	}{
		{
			name: "registration disabled multiple services",
			inputCfg: &ServiceRegistrationHandlerCfg{
				Enabled:      false,
				CheckWatcher: new(mockCheckWatcher),
			},
			inputWorkload: mockWorkload(),
			expectedRPCs:  map[string]int{structs.ServiceRegistrationDeleteByIDRPCMethod: 2},
			expectedError: nil,
			expWatch:      0,
			expUnWatch:    1, // RemoveWorkload works regardless if provider is enabled
		},
		{
			name: "registration enabled multiple services",
			inputCfg: &ServiceRegistrationHandlerCfg{
				Enabled:      true,
				CheckWatcher: new(mockCheckWatcher),
			},
			inputWorkload: mockWorkload(),
			expectedRPCs:  map[string]int{structs.ServiceRegistrationDeleteByIDRPCMethod: 2},
			expectedError: nil,
			expWatch:      0,
			expUnWatch:    1,
		},
	}

	// Create a logger we can use for all tests.
	log := hclog.NewNullLogger()

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {

			// Add the mock RPC functionality.
			mockRPC := mockRPC{callCounts: map[string]int{}}
			tc.inputCfg.RPCFn = mockRPC.RPC

			// Create the handler and run the tests.
			h := NewServiceRegistrationHandler(log, tc.inputCfg)

			h.RemoveWorkload(tc.inputWorkload)

			require.Eventually(t, func() bool {
				return assert.Equal(t, tc.expectedRPCs, mockRPC.calls())
			}, 100*time.Millisecond, 10*time.Millisecond)
			tc.inputCfg.CheckWatcher.(*mockCheckWatcher).assert(t, tc.expWatch, tc.expUnWatch)
		})
	}
}

func TestServiceRegistrationHandler_UpdateWorkload(t *testing.T) {
	testCases := []struct {
		name                 string
		inputCfg             *ServiceRegistrationHandlerCfg
		inputOldWorkload     *serviceregistration.WorkloadServices
		inputNewWorkload     *serviceregistration.WorkloadServices
		expectedRPCs         map[string]int
		expectedError        error
		expWatch, expUnWatch int
	}{
		{
			name: "delete and upsert",
			inputCfg: &ServiceRegistrationHandlerCfg{
				Enabled:      true,
				CheckWatcher: new(mockCheckWatcher),
			},
			inputOldWorkload: mockWorkload(),
			inputNewWorkload: &serviceregistration.WorkloadServices{
				AllocInfo: structs.AllocInfo{
					AllocID: "98ea220b-7ebe-4662-6d74-9868e797717c",
					Task:    "redis",
					Group:   "cache",
					JobID:   "example",
				},
				Canary:            false,
				ProviderNamespace: "default",
				Services: []*structs.Service{
					{
						Name:        "changed-redis-db",
						AddressMode: structs.AddressModeHost,
						PortLabel:   "db",
						Checks: []*structs.ServiceCheck{
							{
								Name:         "changed-check-redis-db",
								CheckRestart: &structs.CheckRestart{Limit: 1},
							},
						},
					},
					{
						Name:        "changed-redis-http",
						AddressMode: structs.AddressModeHost,
						PortLabel:   "http",
						// No check restart this time
					},
				},
				Ports: []structs.AllocatedPortMapping{
					{
						Label:  "db",
						HostIP: "10.10.13.2",
						Value:  23098,
					},
					{
						Label:  "http",
						HostIP: "10.10.13.2",
						Value:  24098,
					},
				},
			},
			expectedRPCs: map[string]int{
				structs.ServiceRegistrationUpsertRPCMethod:     1,
				structs.ServiceRegistrationDeleteByIDRPCMethod: 2,
			},
			expectedError: nil,
			expWatch:      1,
			expUnWatch:    1,
		},
		{
			name: "upsert only",
			inputCfg: &ServiceRegistrationHandlerCfg{
				Enabled:      true,
				CheckWatcher: new(mockCheckWatcher),
			},
			inputOldWorkload: mockWorkload(),
			inputNewWorkload: &serviceregistration.WorkloadServices{
				AllocInfo: structs.AllocInfo{
					AllocID: "98ea220b-7ebe-4662-6d74-9868e797717c",
					Task:    "redis",
					Group:   "cache",
					JobID:   "example",
				},
				Canary:            false,
				ProviderNamespace: "default",
				Services: []*structs.Service{
					{
						Name:        "redis-db",
						AddressMode: structs.AddressModeHost,
						PortLabel:   "db",
						Tags:        []string{"foo"},
						Checks: []*structs.ServiceCheck{
							{
								Name:         "redis-db-check-1",
								CheckRestart: &structs.CheckRestart{Limit: 1},
							},
							{
								Name: "redis-db-check-2",
								// No check restart on this one
							},
						},
					},
					{
						Name:        "redis-http",
						AddressMode: structs.AddressModeHost,
						PortLabel:   "http",
						Tags:        []string{"bar"},
						Checks: []*structs.ServiceCheck{
							{
								Name:         "redis-http-check-1",
								CheckRestart: &structs.CheckRestart{Limit: 1},
							},
							{
								Name:         "redis-http-check-2",
								CheckRestart: &structs.CheckRestart{Limit: 1},
							},
						},
					},
				},
				Ports: []structs.AllocatedPortMapping{
					{
						Label:  "db",
						HostIP: "10.10.13.2",
						Value:  23098,
					},
					{
						Label:  "http",
						HostIP: "10.10.13.2",
						Value:  24098,
					},
				},
			},
			expectedRPCs: map[string]int{
				structs.ServiceRegistrationUpsertRPCMethod: 1,
			},
			expectedError: nil,
			expWatch:      3,
			expUnWatch:    1,
		},
	}

	// Create a logger we can use for all tests.
	log := hclog.NewNullLogger()

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {

			// Add the mock RPC functionality.
			mockRPC := mockRPC{callCounts: map[string]int{}}
			tc.inputCfg.RPCFn = mockRPC.RPC

			// Create the handler and run the tests.
			h := NewServiceRegistrationHandler(log, tc.inputCfg)

			require.Equal(t, tc.expectedError, h.UpdateWorkload(tc.inputOldWorkload, tc.inputNewWorkload))

			require.Eventually(t, func() bool {
				return assert.Equal(t, tc.expectedRPCs, mockRPC.calls())
			}, 100*time.Millisecond, 10*time.Millisecond)
			tc.inputCfg.CheckWatcher.(*mockCheckWatcher).assert(t, tc.expWatch, tc.expUnWatch)
		})
	}

}

func TestServiceRegistrationHandler_dedupUpdatedWorkload(t *testing.T) {
	testCases := []struct {
		inputOldWorkload  *serviceregistration.WorkloadServices
		inputNewWorkload  *serviceregistration.WorkloadServices
		expectedOldOutput *serviceregistration.WorkloadServices
		expectedNewOutput *serviceregistration.WorkloadServices
		name              string
	}{
		{
			inputOldWorkload: mockWorkload(),
			inputNewWorkload: &serviceregistration.WorkloadServices{
				AllocInfo: structs.AllocInfo{
					AllocID: "98ea220b-7ebe-4662-6d74-9868e797717c",
					Task:    "redis",
					Group:   "cache",
					JobID:   "example",
				},
				Canary:            false,
				ProviderNamespace: "default",
				Services: []*structs.Service{
					{
						Name:        "changed-redis-db",
						AddressMode: structs.AddressModeHost,
						PortLabel:   "db",
					},
					{
						Name:        "changed-redis-http",
						AddressMode: structs.AddressModeHost,
						PortLabel:   "http",
					},
				},
				Ports: []structs.AllocatedPortMapping{
					{
						Label:  "db",
						HostIP: "10.10.13.2",
						Value:  23098,
					},
					{
						Label:  "http",
						HostIP: "10.10.13.2",
						Value:  24098,
					},
				},
			},
			expectedOldOutput: mockWorkload(),
			expectedNewOutput: &serviceregistration.WorkloadServices{
				AllocInfo: structs.AllocInfo{
					AllocID: "98ea220b-7ebe-4662-6d74-9868e797717c",
					Task:    "redis",
					Group:   "cache",
					JobID:   "example",
				},
				Canary:            false,
				ProviderNamespace: "default",
				Services: []*structs.Service{
					{
						Name:        "changed-redis-db",
						AddressMode: structs.AddressModeHost,
						PortLabel:   "db",
					},
					{
						Name:        "changed-redis-http",
						AddressMode: structs.AddressModeHost,
						PortLabel:   "http",
					},
				},
				Ports: []structs.AllocatedPortMapping{
					{
						Label:  "db",
						HostIP: "10.10.13.2",
						Value:  23098,
					},
					{
						Label:  "http",
						HostIP: "10.10.13.2",
						Value:  24098,
					},
				},
			},
			name: "service names changed",
		},
		{
			inputOldWorkload: mockWorkload(),
			inputNewWorkload: &serviceregistration.WorkloadServices{
				AllocInfo: structs.AllocInfo{
					AllocID: "98ea220b-7ebe-4662-6d74-9868e797717c",
					Task:    "redis",
					Group:   "cache",
					JobID:   "example",
				},
				Canary:            false,
				ProviderNamespace: "default",
				Services: []*structs.Service{
					{
						Name:        "redis-db",
						AddressMode: structs.AddressModeHost,
						PortLabel:   "db",
						Tags:        []string{"foo"},
					},
					{
						Name:        "redis-http",
						AddressMode: structs.AddressModeHost,
						PortLabel:   "http",
						Tags:        []string{"bar"},
					},
				},
				Ports: []structs.AllocatedPortMapping{
					{
						Label:  "db",
						HostIP: "10.10.13.2",
						Value:  23098,
					},
					{
						Label:  "http",
						HostIP: "10.10.13.2",
						Value:  24098,
					},
				},
			},
			expectedOldOutput: &serviceregistration.WorkloadServices{
				AllocInfo: structs.AllocInfo{
					AllocID: "98ea220b-7ebe-4662-6d74-9868e797717c",
					Task:    "redis",
					Group:   "cache",
					JobID:   "example",
				},
				Canary:            false,
				ProviderNamespace: "default",
				Services:          []*structs.Service{},
				Ports: []structs.AllocatedPortMapping{
					{
						Label:  "db",
						HostIP: "10.10.13.2",
						Value:  23098,
					},
					{
						Label:  "http",
						HostIP: "10.10.13.2",
						Value:  24098,
					},
				},
			},
			expectedNewOutput: &serviceregistration.WorkloadServices{
				AllocInfo: structs.AllocInfo{
					AllocID: "98ea220b-7ebe-4662-6d74-9868e797717c",
					Task:    "redis",
					Group:   "cache",
					JobID:   "example",
				},
				Canary:            false,
				ProviderNamespace: "default",
				Services: []*structs.Service{
					{
						Name:        "redis-db",
						AddressMode: structs.AddressModeHost,
						PortLabel:   "db",
						Tags:        []string{"foo"},
					},
					{
						Name:        "redis-http",
						AddressMode: structs.AddressModeHost,
						PortLabel:   "http",
						Tags:        []string{"bar"},
					},
				},
				Ports: []structs.AllocatedPortMapping{
					{
						Label:  "db",
						HostIP: "10.10.13.2",
						Value:  23098,
					},
					{
						Label:  "http",
						HostIP: "10.10.13.2",
						Value:  24098,
					},
				},
			},
			name: "tags updated",
		},
		{
			inputOldWorkload: mockWorkload(),
			inputNewWorkload: &serviceregistration.WorkloadServices{
				AllocInfo: structs.AllocInfo{
					AllocID: "98ea220b-7ebe-4662-6d74-9868e797717c",
					Task:    "redis",
					Group:   "cache",
					JobID:   "example",
				},
				Canary:            false,
				ProviderNamespace: "default",
				Services: []*structs.Service{
					{
						Name:        "redis-db",
						AddressMode: structs.AddressModeHost,
						PortLabel:   "dbs",
					},
					{
						Name:        "redis-http",
						AddressMode: structs.AddressModeHost,
						PortLabel:   "https",
					},
				},
				Ports: []structs.AllocatedPortMapping{
					{
						Label:  "dbs",
						HostIP: "10.10.13.2",
						Value:  23098,
					},
					{
						Label:  "https",
						HostIP: "10.10.13.2",
						Value:  24098,
					},
				},
			},
			expectedOldOutput: mockWorkload(),
			expectedNewOutput: &serviceregistration.WorkloadServices{
				AllocInfo: structs.AllocInfo{
					AllocID: "98ea220b-7ebe-4662-6d74-9868e797717c",
					Task:    "redis",
					Group:   "cache",
					JobID:   "example",
				},
				Canary:            false,
				ProviderNamespace: "default",
				Services: []*structs.Service{
					{
						Name:        "redis-db",
						AddressMode: structs.AddressModeHost,
						PortLabel:   "dbs",
					},
					{
						Name:        "redis-http",
						AddressMode: structs.AddressModeHost,
						PortLabel:   "https",
					},
				},
				Ports: []structs.AllocatedPortMapping{
					{
						Label:  "dbs",
						HostIP: "10.10.13.2",
						Value:  23098,
					},
					{
						Label:  "https",
						HostIP: "10.10.13.2",
						Value:  24098,
					},
				},
			},
			name: "canary tags updated",
		},
	}

	s := &ServiceRegistrationHandler{}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actualOld, actualNew := s.dedupUpdatedWorkload(tc.inputOldWorkload, tc.inputNewWorkload)
			require.ElementsMatch(t, tc.expectedOldOutput.Services, actualOld.Services)
			require.ElementsMatch(t, tc.expectedNewOutput.Services, actualNew.Services)
		})
	}
}

func mockWorkload() *serviceregistration.WorkloadServices {
	return &serviceregistration.WorkloadServices{
		AllocInfo: structs.AllocInfo{
			AllocID: "98ea220b-7ebe-4662-6d74-9868e797717c",
			Task:    "redis",
			Group:   "cache",
			JobID:   "example",
		},
		Canary:            false,
		ProviderNamespace: "default",
		Services: []*structs.Service{
			{
				Name:        "redis-db",
				AddressMode: structs.AddressModeHost,
				PortLabel:   "db",
			},
			{
				Name:        "redis-http",
				AddressMode: structs.AddressModeHost,
				PortLabel:   "http",
				Checks: []*structs.ServiceCheck{
					{
						Name:     "check1",
						Type:     "http",
						Interval: 5 * time.Second,
						Timeout:  1 * time.Second,
						CheckRestart: &structs.CheckRestart{
							Limit: 1,
							Grace: 1,
						},
					},
				},
			},
		},
		Ports: []structs.AllocatedPortMapping{
			{
				Label:  "db",
				HostIP: "10.10.13.2",
				Value:  23098,
			},
			{
				Label:  "http",
				HostIP: "10.10.13.2",
				Value:  24098,
			},
		},
	}
}

// mockRPC mocks and tracks RPC calls made for testing.
type mockRPC struct {

	// callCounts tracks how many times each RPC method has been called. The
	// lock should be used to access this.
	callCounts map[string]int
	l          sync.RWMutex
}

// calls returns the mapping counting the number of calls made to each RPC
// method.
func (mr *mockRPC) calls() map[string]int {
	mr.l.RLock()
	defer mr.l.RUnlock()
	return mr.callCounts
}

// RPC mocks the server RPCs, acting as though any request succeeds.
func (mr *mockRPC) RPC(method string, _, _ interface{}) error {
	switch method {
	case structs.ServiceRegistrationUpsertRPCMethod, structs.ServiceRegistrationDeleteByIDRPCMethod:
		mr.l.Lock()
		mr.callCounts[method]++
		mr.l.Unlock()
		return nil
	default:
		return fmt.Errorf("unexpected RPC method: %v", method)
	}
}

func TestServiceRegistrationHandler_generateNomadServiceRegistration_AddressFamily(t *testing.T) {
	ci.Parallel(t)

	h := NewServiceRegistrationHandler(testlog.HCLogger(t), &ServiceRegistrationHandlerCfg{
		Enabled: true, CheckWatcher: new(mockCheckWatcher), NodeID: "n1", Datacenter: "dc1",
	}).(*ServiceRegistrationHandler)
	t.Cleanup(h.Shutdown)
	workload := mockWorkload()
	workload.NetworkStatus = &structs.AllocNetworkStatus{
		InterfaceName: "eth0", Address: "172.26.64.5", AddressIPv4: "172.26.64.5", AddressIPv6: "fd00:1::5",
	}
	svc := &structs.Service{Name: "web", AddressMode: structs.AddressModeAlloc, PortLabel: "9090"}

	reg, err := h.generateNomadServiceRegistration(svc, workload)
	must.NoError(t, err)
	must.Eq(t, "172.26.64.5", reg.Address, must.Sprint("without a family the first address, as before"))

	svc.AddressFamily = structs.ServiceAddressFamilyIPv6
	reg, err = h.generateNomadServiceRegistration(svc, workload)
	must.NoError(t, err)
	must.Eq(t, "fd00:1::5", reg.Address)
	must.Eq(t, 9090, reg.Port)

	workload.NetworkStatus.AddressIPv6 = ""
	_, err = h.generateNomadServiceRegistration(svc, workload)
	must.ErrorContains(t, err, "no ipv6 address")
}

// catalog is the catalog of the servers, as the requests of a handler see it.
type catalog struct {
	mu       sync.Mutex
	services map[string]*structs.ServiceRegistration

	// away makes the servers fail every request
	away bool

	// refuse is the allocation whose registrations the servers do not take.
	// As the servers do, they then take nothing of the request.
	refuse string

	// hold keeps the registrations of this allocation waiting for release
	hold    string
	held    chan struct{}
	release chan struct{}

	upserts int // requests, also those that failed
	deletes int
	log     []string // what the servers took, in order
}

func newCatalog() *catalog {
	return &catalog{
		services: make(map[string]*structs.ServiceRegistration),
		held:     make(chan struct{}, 1),
		release:  make(chan struct{}),
	}
}

func (c *catalog) rpc(_ string, args, _ any) error {
	switch req := args.(type) {
	case *structs.ServiceRegistrationUpsertRequest:
		c.mu.Lock()
		hold := c.hold != "" && req.Services[0].AllocID == c.hold
		c.mu.Unlock()
		if hold {
			c.held <- struct{}{}
			<-c.release
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.upserts++
		if c.away {
			return errors.New("No cluster leader")
		}
		for _, reg := range req.Services {
			if reg.AllocID == c.refuse {
				return fmt.Errorf("rpc error: %w", structs.ErrPermissionDenied)
			}
		}
		for _, reg := range req.Services {
			c.services[reg.ID] = reg
			c.log = append(c.log, "+"+reg.ServiceName)
		}
	case *structs.ServiceRegistrationDeleteByIDRequest:
		c.mu.Lock()
		defer c.mu.Unlock()
		c.deletes++
		if c.away {
			return errors.New("No cluster leader")
		}
		reg, ok := c.services[req.ID]
		if !ok {
			return errors.New("service registration not found")
		}
		delete(c.services, req.ID)
		c.log = append(c.log, "-"+reg.ServiceName)
	}
	return nil
}

// set changes the behaviour of the servers.
func (c *catalog) set(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn()
}

// totals returns the number of registrations, and of the requests of each kind.
func (c *catalog) totals() (services, upserts, deletes int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.services), c.upserts, c.deletes
}

// count returns the number of registrations of an allocation.
func (c *catalog) count(allocID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, reg := range c.services {
		if reg.AllocID == allocID {
			n++
		}
	}
	return n
}

func catalogHandler(t *testing.T, c *catalog) *ServiceRegistrationHandler {
	h := NewServiceRegistrationHandler(testlog.HCLogger(t), &ServiceRegistrationHandlerCfg{
		Enabled: true, CheckWatcher: new(mockCheckWatcher), NodeID: "n1", Datacenter: "dc1", RPCFn: c.rpc,
	}).(*ServiceRegistrationHandler)
	t.Cleanup(h.Shutdown)
	return h
}

// otherWorkload returns a workload like mockWorkload of another allocation.
func otherWorkload(allocID string) *serviceregistration.WorkloadServices {
	w := mockWorkload()
	w.AllocInfo.AllocID = allocID
	return w
}

// The servers lose the registrations of a node that they mark down. Those of
// the running workloads are sent again when it is back, and no others.
func TestServiceRegistrationHandler_Reassert(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		c := newCatalog()
		h := catalogHandler(t, c)
		h.Reassert() // nothing registered, nothing sent
		time.Sleep(time.Minute)
		_, upserts, _ := c.totals()
		must.Zero(t, upserts)

		running, stopped := mockWorkload(), otherWorkload("stopped")
		must.NoError(t, h.RegisterWorkload(running))
		must.NoError(t, h.RegisterWorkload(stopped))
		h.RemoveWorkload(stopped)

		c.set(func() { clear(c.services) })
		h.Reassert()
		time.Sleep(time.Second)
		must.Eq(t, 2, c.count(running.AllocInfo.AllocID))
		must.Zero(t, c.count("stopped"))
	})
}

// A task that starts while the servers are away runs, and its services are in
// the catalog when the servers are back.
func TestServiceRegistrationHandler_RegisterWorkload_ServersAway(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		c := newCatalog()
		h := catalogHandler(t, c)
		c.set(func() { c.away = true })

		w := mockWorkload()
		must.NoError(t, h.RegisterWorkload(w))
		time.Sleep(10 * time.Minute)

		c.set(func() {
			must.Between(t, 20, c.upserts, 50, must.Sprint("requests in 10 minutes"))
			c.away = false
			c.upserts = 0
		})
		must.NoError(t, h.RegisterWorkload(otherWorkload("other")))
		time.Sleep(time.Second)
		must.Eq(t, 2, c.count(w.AllocInfo.AllocID), must.Sprint("the servers answer, but the loop still waits"))
		_, upserts, _ := c.totals()
		must.Eq(t, 2, upserts)
	})
}

// Without another request the loop finds out by itself that the servers are back.
func TestServiceRegistrationHandler_RegisterWorkload_ServersBack(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		c := newCatalog()
		h := catalogHandler(t, c)
		c.set(func() { c.away = true })
		for i := range 5 {
			must.NoError(t, h.RegisterWorkload(otherWorkload(fmt.Sprint(i))))
		}
		time.Sleep(10 * time.Minute)
		c.set(func() { c.away, c.upserts = false, 0 })
		time.Sleep(awayRetryLimit + syncInterval)
		services, upserts, _ := c.totals()
		must.Eq(t, 10, services)
		must.Eq(t, 1, upserts, must.Sprint("all in one request"))
	})
}

// The task restarts while the servers are away: what they get at last is the
// registration, not the removal before it.
func TestServiceRegistrationHandler_RestartWhileServersAway(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		c := newCatalog()
		h := catalogHandler(t, c)
		w := mockWorkload()
		must.NoError(t, h.RegisterWorkload(w))

		c.set(func() { c.away = true })
		h.RemoveWorkload(w)
		c.set(func() { c.away = false })
		must.NoError(t, h.RegisterWorkload(w))
		time.Sleep(time.Minute)
		must.Eq(t, 2, c.count(w.AllocInfo.AllocID))
	})
}

// A removal that the servers did not take is sent until they have it.
func TestServiceRegistrationHandler_RemoveWorkload_ServersAway(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		c := newCatalog()
		h := catalogHandler(t, c)
		w := mockWorkload()
		must.NoError(t, h.RegisterWorkload(w))

		c.set(func() { c.away = true })
		h.RemoveWorkload(w)
		time.Sleep(10 * time.Minute)
		c.set(func() { c.away = false })
		time.Sleep(awayRetryLimit + syncInterval)
		services, _, before := c.totals()
		must.Zero(t, services)

		time.Sleep(10 * time.Minute)
		_, _, after := c.totals()
		must.Eq(t, before, after, must.Sprint("the servers know it, nothing is left to send"))
	})
}

// A request that waits for the servers holds up no other workload.
func TestServiceRegistrationHandler_WaitsForOwnRequestOnly(t *testing.T) {
	ci.Parallel(t)
	c := newCatalog()
	h := catalogHandler(t, c)
	running := otherWorkload("running")
	must.NoError(t, h.RegisterWorkload(running))

	c.set(func() { c.hold = "slow" })
	slow := make(chan error, 1)
	go func() { slow <- h.RegisterWorkload(otherWorkload("slow")) }()
	<-c.held

	others := make(chan error, 1)
	go func() {
		h.RemoveWorkload(running)
		others <- h.RegisterWorkload(otherWorkload("started"))
	}()
	select {
	case err := <-others:
		must.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Error("the stop and the start of other workloads wait for the registration")
	}
	close(c.release)
	must.NoError(t, <-slow)
}

// A workload that stops while its registration is on its way is removed after it.
func TestServiceRegistrationHandler_RemoveWorkload_DuringRegistration(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		c := newCatalog()
		h := catalogHandler(t, c)
		w := mockWorkload()
		c.set(func() { c.hold = w.AllocInfo.AllocID })
		go func() { _ = h.RegisterWorkload(w) }()
		<-c.held

		h.RemoveWorkload(w)
		_, _, deletes := c.totals()
		must.Zero(t, deletes, must.Sprint("the removal overtook the registration"))
		close(c.release)
		synctest.Wait()
		services, _, deletes := c.totals()
		must.Zero(t, services)
		must.Eq(t, 2, deletes)
	})
}

// The servers refuse a request as a whole. The registrations of the others are
// in the catalog all the same, and only the caller of the refused one is told.
func TestServiceRegistrationHandler_RefusedRegistration(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		c := newCatalog()
		h := catalogHandler(t, c)
		c.set(func() { c.refuse = "refused" })
		refused := otherWorkload("refused")
		must.ErrorIs(t, h.RegisterWorkload(refused), structs.ErrPermissionDenied)
		must.NoError(t, h.RegisterWorkload(otherWorkload("a")))
		must.NoError(t, h.RegisterWorkload(otherWorkload("b")))

		c.set(func() { clear(c.services) })
		h.Reassert()
		time.Sleep(time.Second)
		must.Eq(t, 2, c.count("a"))
		must.Eq(t, 2, c.count("b"))

		c.set(func() { c.upserts = 0 })
		time.Sleep(time.Hour)
		_, upserts, _ := c.totals()
		must.Between(t, 20, upserts, 70, must.Sprint("requests for the two refused registrations in an hour"))

		// they are taken once nothing stands against them
		c.set(func() { c.refuse = "" })
		time.Sleep(refusedRetryLimit + syncInterval)
		must.Eq(t, 2, c.count("refused"))
	})
}

// An update registers the new services before it removes the old ones, and
// removes those also when the servers refuse the new ones.
func TestServiceRegistrationHandler_UpdateWorkload_Order(t *testing.T) {
	ci.Parallel(t)

	renamed := func(w *serviceregistration.WorkloadServices) *serviceregistration.WorkloadServices {
		w = w.Copy()
		for _, service := range w.Services {
			service.Name = "new-" + service.Name
		}
		return w
	}
	t.Run("taken", func(t *testing.T) {
		c := newCatalog()
		h := catalogHandler(t, c)
		w := mockWorkload()
		must.NoError(t, h.RegisterWorkload(w))
		c.set(func() { c.log = nil })
		must.NoError(t, h.UpdateWorkload(w, renamed(w)))
		must.Len(t, 4, c.log)
		must.SliceContainsAll(t, []string{"+new-redis-db", "+new-redis-http"}, c.log[:2])
	})
	t.Run("refused", func(t *testing.T) {
		c := newCatalog()
		h := catalogHandler(t, c)
		w := mockWorkload()
		must.NoError(t, h.RegisterWorkload(w))
		c.set(func() { c.refuse = w.AllocInfo.AllocID })
		must.ErrorIs(t, h.UpdateWorkload(w, renamed(w)), structs.ErrPermissionDenied)
		services, _, _ := c.totals()
		must.Zero(t, services)
	})
}

// The waits double up to the limit, and are spread over their second half.
func TestRetryWait(t *testing.T) {
	ci.Parallel(t)

	for tries, whole := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		for range 100 {
			must.Between(t, whole/2, retryWait(time.Minute, uint64(tries)), whole)
		}
	}
	seen := make(map[time.Duration]bool)
	for range 100 {
		wait := retryWait(awayRetryLimit, 1000)
		must.Between(t, awayRetryLimit/2, wait, awayRetryLimit)
		seen[wait.Truncate(time.Second)] = true
	}
	must.Greater(t, 5, len(seen))
}

// watchedChecks is a check watcher that knows which checks it watches.
type watchedChecks struct {
	mockCheckWatcher
	ids *set.Set[string]
}

func (w *watchedChecks) Watch(_, _, id string, _ *structs.ServiceCheck, _ serviceregistration.WorkloadRestarter) {
	w.ids.Insert(id)
}

func (w *watchedChecks) Unwatch(id string) { w.ids.Remove(id) }

// After an update in place exactly the checks of the new version are watched.
func TestServiceRegistrationHandler_UpdateWorkload_Watches(t *testing.T) {
	ci.Parallel(t)

	workload := func(interval time.Duration, restart *structs.CheckRestart) *serviceregistration.WorkloadServices {
		w := mockWorkload()
		service := w.Services[0].Copy()
		service.Checks = []*structs.ServiceCheck{{
			Name: "alive", Type: structs.ServiceCheckTCP, PortLabel: service.PortLabel,
			Interval: interval, Timeout: time.Second, CheckRestart: restart,
		}}
		w.Services = []*structs.Service{service}
		return w
	}
	ids := func(w *serviceregistration.WorkloadServices) []string {
		if !w.Services[0].Checks[0].TriggersRestarts() {
			return nil
		}
		return []string{watchID(w, w.Services[0], w.Services[0].Checks[0])}
	}

	restart := &structs.CheckRestart{Limit: 3, Grace: time.Second}
	old := workload(10*time.Second, restart)
	for name, updated := range map[string]*serviceregistration.WorkloadServices{
		"unchanged":             workload(10*time.Second, restart),
		"interval changed":      workload(20*time.Second, restart),
		"check_restart removed": workload(10*time.Second, nil),
	} {
		t.Run(name, func(t *testing.T) {
			watcher := &watchedChecks{ids: set.New[string](1)}
			rpc := mockRPC{callCounts: map[string]int{}}
			h := NewServiceRegistrationHandler(testlog.HCLogger(t), &ServiceRegistrationHandlerCfg{
				Enabled: true, CheckWatcher: watcher, RPCFn: rpc.RPC,
			})
			must.NoError(t, h.RegisterWorkload(old))
			must.SliceContainsAll(t, ids(old), watcher.ids.Slice())
			must.NoError(t, h.UpdateWorkload(old, updated))
			must.SliceContainsAll(t, ids(updated), watcher.ids.Slice())
			h.RemoveWorkload(updated)
			must.Zero(t, watcher.ids.Size())
		})
	}
}
