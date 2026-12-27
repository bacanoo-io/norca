// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/checks/checkstore"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// serviceWithCheck returns a group service with one HTTP check, which takes
// its port from the service.
func serviceWithCheck(name, addr, port string) *structs.Service {
	return &structs.Service{
		Name:        name,
		PortLabel:   port,
		AddressMode: structs.AddressModeAuto,
		Address:     addr,
		Provider:    structs.ServiceProviderNomad,
		Checks: []*structs.ServiceCheck{{
			Name:     "alive",
			Type:     structs.ServiceCheckHTTP,
			Path:     "/health",
			Method:   http.MethodGet,
			Interval: 100 * time.Millisecond,
			Timeout:  5 * time.Second,
			Header:   map[string][]string{"X-Version": {"1"}},
		}},
	}
}

// checksHookOf returns the checks hook of an allocation with the given group
// services.
func checksHookOf(t *testing.T, addr string, shim func(checkstore.Shim) checkstore.Shim, services ...*structs.Service) (*checksHook, *structs.Allocation) {
	t.Helper()
	logger := testlog.HCLogger(t)
	alloc := mock.Alloc()
	group := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
	group.Tasks[0].Services = nil
	group.Services = services
	for _, s := range services {
		s.Canonicalize(alloc.Job.ID, group.Name, "group", alloc.Namespace)
	}
	store := makeCheckStore(logger)
	if shim != nil {
		store = shim(store)
	}
	h := newChecksHook(logger, alloc, store, mock.NewNetworkStatus(addr), func() *taskenv.Builder {
		return taskenv.NewBuilder(mock.Node(), alloc, nil, alloc.Job.Region)
	})
	return h, alloc
}

// updateService runs the update of the hook with a copy of alloc in which
// change was made to its first group service.
func updateService(t *testing.T, h *checksHook, alloc *structs.Allocation, change func(*structs.Service)) *structs.Allocation {
	t.Helper()
	next := alloc.Copy()
	change(next.Job.LookupTaskGroup(next.TaskGroup).Services[0])
	must.NoError(t, h.Update(&interfaces.RunnerUpdateRequest{Alloc: next}))
	return next
}

func startCheckServer(t *testing.T, handler http.HandlerFunc) (addr, port string) {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	addr, port, err := net.SplitHostPort(ts.Listener.Addr().String())
	must.NoError(t, err)
	return addr, port
}

// Two services of a group may have a check of the same name and settings. Each
// check runs against the port of its own service.
func TestChecksHook_SameCheckOfTwoServices(t *testing.T) {
	ci.Parallel(t)

	addr, goodPort := startCheckServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	_, badPort := startCheckServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	h, alloc := checksHookOf(t, addr, nil, serviceWithCheck("api", addr, goodPort), serviceWithCheck("admin", addr, badPort))
	must.NoError(t, h.Prerun())
	defer h.PreKill()

	want := map[string]structs.CheckStatus{"api": structs.CheckSuccess, "admin": structs.CheckFailure}
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			got := make(map[string]structs.CheckStatus)
			for _, result := range h.shim.List(alloc.ID) {
				got[result.Service] = result.Status
			}
			return got["api"] == want["api"] && got["admin"] == want["admin"]
		}),
		wait.Timeout(10*time.Second),
		wait.Gap(50*time.Millisecond),
	))
}

// recordingStore keeps the statuses that were set.
type recordingStore struct {
	checkstore.Shim

	lock     sync.Mutex
	statuses []structs.CheckStatus
}

func (s *recordingStore) Set(allocID string, result *structs.CheckQueryResult) error {
	s.lock.Lock()
	s.statuses = append(s.statuses, result.Status)
	s.lock.Unlock()
	return s.Shim.Set(allocID, result)
}

func (s *recordingStore) Replace(allocID string, before, result *structs.CheckQueryResult) bool {
	stored := s.Shim.Replace(allocID, before, result)
	if stored {
		s.lock.Lock()
		s.statuses = append(s.statuses, result.Status)
		s.lock.Unlock()
	}
	return stored
}

// A check that is changed in place runs with its new settings. Its result stays
// until the first one of the new settings, and the request of the old settings
// that is interrupted by the update is no result.
func TestChecksHook_Update_ChangedCheck(t *testing.T) {
	ci.Parallel(t)

	var lock sync.Mutex
	seen := make(map[string]int) // requests by version
	hang := false                // the requests of version 1 get no answer
	count := func(version string) int {
		lock.Lock()
		defer lock.Unlock()
		return seen[version]
	}

	addr, port := startCheckServer(t, func(w http.ResponseWriter, r *http.Request) {
		version := r.Header.Get("X-Version")
		lock.Lock()
		seen[version]++
		wait := hang && version == "1"
		lock.Unlock()
		if wait {
			<-r.Context().Done()
		}
	})

	store := &recordingStore{}
	h, alloc := checksHookOf(t, addr, func(s checkstore.Shim) checkstore.Shim {
		store.Shim = s
		return store
	}, serviceWithCheck("api", addr, port))
	must.NoError(t, h.Prerun())
	defer h.PreKill()

	status := func() structs.CheckStatus {
		for _, result := range store.List(alloc.ID) {
			return result.Status
		}
		return ""
	}
	eventually := func(f func() bool) {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(f), wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
	}
	eventually(func() bool { return status() == structs.CheckSuccess })

	// a request of the old settings is on its way during the update
	lock.Lock()
	hang = true
	before := seen["1"]
	lock.Unlock()
	eventually(func() bool { return count("1") > before })

	updateService(t, h, alloc, func(s *structs.Service) {
		s.Checks[0].Header = map[string][]string{"X-Version": {"2"}}
	})
	must.Eq(t, structs.CheckSuccess, status())
	must.MapLen(t, 1, h.observers)

	eventually(func() bool { return count("2") > 1 })
	old := count("1")
	eventually(func() bool { return count("2") > 4 })
	must.Eq(t, old, count("1"), must.Sprint("the check still runs with its old settings"))

	store.lock.Lock()
	defer store.lock.Unlock()
	must.SliceNotContains(t, store.statuses, structs.CheckFailure)
}

// The observer of a check is replaced only when something that it uses has
// changed.
func TestChecksHook_Update_Observer(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name     string
		change   func(*structs.Service)
		replaced bool
	}{
		{"nothing", func(*structs.Service) {}, false},
		{"tags of the service", func(s *structs.Service) { s.Tags = []string{"new"} }, false},
		{"header", func(s *structs.Service) { s.Checks[0].Header = nil }, true},
		{"body", func(s *structs.Service) { s.Checks[0].Body = "new" }, true},
		{"tls_skip_verify", func(s *structs.Service) { s.Checks[0].TLSSkipVerify = true }, true},
		{"success_before_passing", func(s *structs.Service) { s.Checks[0].SuccessBeforePassing = 3 }, true},
		{"failures_before_critical", func(s *structs.Service) { s.Checks[0].FailuresBeforeCritical = 3 }, true},
		{"address of the service", func(s *structs.Service) { s.Address = "127.0.0.2" }, true},
		{"address family of the service", func(s *structs.Service) { s.AddressFamily = "ipv6" }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service := serviceWithCheck("api", "127.0.0.1", "80")
			service.Checks[0].Interval = time.Hour
			h, alloc := checksHookOf(t, "127.0.0.1", nil, service)
			must.NoError(t, h.Prerun())
			defer h.PreKill()

			only := func() *observer {
				t.Helper()
				must.MapLen(t, 1, h.observers)
				for _, o := range h.observers {
					return o
				}
				return nil
			}
			before := only()
			next := updateService(t, h, alloc, tc.change)
			after := only()
			must.Eq(t, tc.replaced, before != after)
			must.Eq(t, tc.replaced, before.ctx.Err() != nil, must.Sprint("the old observer runs on or was stopped"))
			must.NoError(t, after.ctx.Err())

			group := next.Job.LookupTaskGroup(next.TaskGroup)
			want := group.Services[0]
			must.True(t, after.check.Equal(want.Checks[0]))
			must.Eq(t, group.HasHostNetwork(), after.qc.HostNetwork)
			must.Eq(t, want.Address, after.qc.CustomAddress)
			must.Eq(t, want.AddressFamily, after.qc.ServiceAddressFamily)
		})
	}
}

// After a restart of the client the store may have a result of a check that has
// no observer.
func TestChecksHook_Update_ResultWithoutObserver(t *testing.T) {
	ci.Parallel(t)

	service := serviceWithCheck("api", "127.0.0.1", "80")
	service.Checks[0].Interval = time.Hour
	h, alloc := checksHookOf(t, "127.0.0.1", nil, service)
	must.NoError(t, h.shim.Set(alloc.ID, &structs.CheckQueryResult{ID: "gone", Status: structs.CheckSuccess}))
	must.NoError(t, h.Prerun())
	defer h.PreKill()

	updateService(t, h, alloc, func(*structs.Service) {})
	must.MapLen(t, 1, h.shim.List(alloc.ID))
	must.MapNotContainsKey(t, h.shim.List(alloc.ID), "gone")
	must.MapLen(t, 1, h.observers)
}
