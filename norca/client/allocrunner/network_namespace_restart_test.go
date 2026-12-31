// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner"
	"github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/client/taskenv"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
)

// TestNetworkHook_Prerun_ReportsNewNamespace checks that the network hook
// tells the alloc runner when it had to create the network namespace, and
// only then: a namespace that was there already, configured or configured
// again in place, is the one the reattached tasks run in.
func TestNetworkHook_Prerun_ReportsNewNamespace(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name       string
		created    bool
		configured bool
		want       int
		wantNew    bool // the rules of an earlier one are not in it
	}{
		{name: "new namespace", created: true, want: 1, wantNew: true},
		{name: "namespace kept", configured: true, want: 0},
		{name: "kept namespace configured again", configured: false, want: 0, wantNew: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			alloc := mock.Alloc()
			alloc.Job.TaskGroups[0].Networks = []*structs.NetworkResource{{Mode: "bridge"}}
			spec := &drivers.NetworkIsolationSpec{Mode: drivers.NetIsolationModeGroup, Path: "/var/run/netns/" + alloc.ID}
			nm := &testutils.MockDriver{MockNetworkManager: testutils.MockNetworkManager{
				CreateNetworkF: func(string, *drivers.NetworkCreateRequest) (*drivers.NetworkIsolationSpec, bool, error) {
					return spec, tc.created, nil
				},
			}}
			conf := &recordingConfigurator{status: &structs.AllocNetworkStatus{InterfaceName: "eth0", Address: "172.26.64.20"}}
			status := &recordingStatusSetter{status: &structs.AllocNetworkStatus{InterfaceName: "eth0", Address: "172.26.64.2"}}
			env := taskenv.NewBuilder(mock.Node(), alloc, nil, alloc.Job.Region).Build()
			hook := newNetworkHook(testlog.HCLogger(t), noopIsolationSetter{}, alloc, nm, conf, status, env)
			hook.namespaceConfigured = func(string) (bool, error) { return tc.configured, nil }

			reported := 0
			hook.namespaceCreated = func() { reported++ }

			must.NoError(t, hook.Prerun())
			must.Eq(t, tc.want, reported)
			must.Eq(t, tc.wantNew, hook.networkCreated())
		})
	}

	t.Run("nobody listens", func(t *testing.T) {
		alloc := mock.Alloc()
		alloc.Job.TaskGroups[0].Networks = []*structs.NetworkResource{{Mode: "bridge"}}
		nm := &testutils.MockDriver{MockNetworkManager: testutils.MockNetworkManager{
			CreateNetworkF: func(string, *drivers.NetworkCreateRequest) (*drivers.NetworkIsolationSpec, bool, error) {
				return &drivers.NetworkIsolationSpec{Mode: drivers.NetIsolationModeGroup, Path: "/var/run/netns/x"}, true, nil
			},
		}}
		conf := &recordingConfigurator{status: &structs.AllocNetworkStatus{Address: "172.26.64.21"}}
		env := taskenv.NewBuilder(mock.Node(), alloc, nil, alloc.Job.Region).Build()
		hook := newNetworkHook(testlog.HCLogger(t), noopIsolationSetter{}, alloc, nm, conf, &recordingStatusSetter{}, env)
		must.NoError(t, hook.Prerun())
	})
}

// TestNetworkHook_Prerun_NewNamespaceReleasesEarlierState checks that a
// namespace created for an alloc that had a network before (a client restart
// that found the namespace gone) is set up after the network state of the
// earlier namespace is released, as the IPAM of the bridge refuses a second
// address for the same alloc. A first start releases nothing.
func TestNetworkHook_Prerun_NewNamespaceReleasesEarlierState(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name     string
		restored *structs.AllocNetworkStatus
		want     []string
	}{
		{name: "first start", want: []string{"setup"}},
		{name: "after a client restart", restored: &structs.AllocNetworkStatus{InterfaceName: "eth0", Address: "172.26.64.2"},
			want: []string{"teardown", "setup"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			alloc := mock.Alloc()
			alloc.Job.TaskGroups[0].Networks = []*structs.NetworkResource{{Mode: "bridge"}}
			nm := &testutils.MockDriver{MockNetworkManager: testutils.MockNetworkManager{
				CreateNetworkF: func(string, *drivers.NetworkCreateRequest) (*drivers.NetworkIsolationSpec, bool, error) {
					return &drivers.NetworkIsolationSpec{Mode: drivers.NetIsolationModeGroup, Path: "/var/run/netns/" + alloc.ID}, true, nil
				},
			}}
			conf := &recordingConfigurator{status: &structs.AllocNetworkStatus{InterfaceName: "eth0", Address: "172.26.64.3"}}
			status := &recordingStatusSetter{status: tc.restored}
			env := taskenv.NewBuilder(mock.Node(), alloc, nil, alloc.Job.Region).Build()
			hook := newNetworkHook(testlog.HCLogger(t), noopIsolationSetter{}, alloc, nm, conf, status, env)

			must.NoError(t, hook.Prerun())
			must.Eq(t, tc.want, conf.calls)
			must.Eq(t, "172.26.64.3", status.status.Address)
		})
	}
}

// restartRecorder is a reattached task whose restart gives err.
type restartRecorder struct {
	err error

	lock     sync.Mutex
	events   []*structs.TaskEvent
	failures []bool
	failed   []string
}

func (r *restartRecorder) Restart(_ context.Context, event *structs.TaskEvent, failure bool) error {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.events = append(r.events, event)
	r.failures = append(r.failures, failure)
	return r.err
}

func (r *restartRecorder) MarkFailedKill(reason string) {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.failed = append(r.failed, reason)
}

// TestRestartInNewNamespace checks that every reattached task is restarted
// once with an event that names the new namespace, as a restart that is not
// a failure, and that a task whose restart is refused fails.
func TestRestartInNewNamespace(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name     string
		err      error
		wantFail bool
	}{
		{name: "restarted", err: nil},
		{name: "exited meanwhile", err: taskrunner.ErrTaskNotRunning},
		{name: "restart refused", err: errors.New("driver refused the stop"), wantFail: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			web := &restartRecorder{err: tc.err}
			sidecar := &restartRecorder{}
			restartInNewNamespace(testlog.HCLogger(t), map[string]reattachedTask{"web": web, "sidecar": sidecar})

			for name, task := range map[string]*restartRecorder{"web": web, "sidecar": sidecar} {
				must.Len(t, 1, task.events, must.Sprintf("task %s", name))
				must.Eq(t, structs.TaskRestartSignal, task.events[0].Type)
				must.Eq(t, "network namespace was recreated", task.events[0].RestartReason)
				must.Eq(t, []bool{false}, task.failures, must.Sprintf("task %s: the restart is not a failure", name))
			}
			must.SliceEmpty(t, sidecar.failed)
			if tc.wantFail {
				must.Len(t, 1, web.failed)
				must.StrContains(t, web.failed[0], "driver refused the stop")
			} else {
				must.SliceEmpty(t, web.failed)
			}
		})
	}
}

// namespaceRestartEvents returns the events of a task that restart it for a
// recreated network namespace.
func namespaceRestartEvents(ts *structs.TaskState) []*structs.TaskEvent {
	var events []*structs.TaskEvent
	for _, e := range ts.Events {
		if e.Type == structs.TaskRestartSignal && e.RestartReason == namespaceRecreatedReason {
			events = append(events, e)
		}
	}
	return events
}

// TestAllocRunner_RestartsReattachedTasksInNewNamespace runs a mock task,
// shuts the alloc runner down as a client restart does, and restores it: when
// the network namespace of the alloc was created again, the reattached task
// is restarted, without a count against its restart policy. A first start
// always creates the namespace and restarts nothing.
func TestAllocRunner_RestartsReattachedTasksInNewNamespace(t *testing.T) {
	ci.Parallel(t)

	for _, created := range []bool{true, false} {
		t.Run(map[bool]string{true: "namespace recreated", false: "namespace kept"}[created], func(t *testing.T) {
			alloc := mock.Alloc()
			task := alloc.Job.TaskGroups[0].Tasks[0]
			task.Driver = "mock_driver"
			task.Config = map[string]interface{}{"run_for": "1m"}
			alloc.Job.TaskGroups[0].RestartPolicy = &structs.RestartPolicy{
				Attempts: 0, Mode: structs.RestartPolicyModeFail, Interval: time.Minute, Delay: time.Second,
			}

			conf, cleanup := testAllocRunnerConfig(t, alloc)
			defer cleanup()
			conf.StateDB = state.NewMemDB(conf.Logger)

			running := func(ar *allocRunner) wait.Option {
				return wait.BoolFunc(func() bool {
					return ar.tasks[task.Name].TaskState().State == structs.TaskStateRunning
				})
			}

			first, err := NewAllocRunner(conf)
			must.NoError(t, err)
			ar1 := first.(*allocRunner)
			ar1.noteNamespaceCreated() // the first start creates the namespace
			go ar1.Run()
			must.Wait(t, wait.InitialSuccess(running(ar1), wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
			ar1.Shutdown()
			<-ar1.ShutdownCh()
			must.SliceEmpty(t, namespaceRestartEvents(ar1.tasks[task.Name].TaskState()),
				must.Sprint("a first start restarted its task"))

			second, err := NewAllocRunner(conf)
			must.NoError(t, err)
			ar2 := second.(*allocRunner)
			must.NoError(t, ar2.Restore())
			must.True(t, ar2.tasks[task.Name].HasDriverHandle(), must.Sprint("the task was not reattached"))
			must.True(t, ar2.hasReattachedTask())
			if created {
				ar2.noteNamespaceCreated()
			}
			go ar2.Run()
			defer destroy(ar2)

			if !created {
				time.Sleep(500 * time.Millisecond)
				ts := ar2.tasks[task.Name].TaskState()
				must.SliceEmpty(t, namespaceRestartEvents(ts))
				must.Eq(t, structs.TaskStateRunning, ts.State)
				return
			}

			// The restart signal, then a new start of the task.
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
				ts := ar2.tasks[task.Name].TaskState()
				signaled := false
				for _, e := range ts.Events {
					switch {
					case e.Type == structs.TaskRestartSignal && e.RestartReason == namespaceRecreatedReason:
						signaled = true
					case signaled && e.Type == structs.TaskStarted:
						return ts.State == structs.TaskStateRunning
					}
				}
				return false
			}), wait.Timeout(15*time.Second), wait.Gap(20*time.Millisecond)))

			ts := ar2.tasks[task.Name].TaskState()
			must.Len(t, 1, namespaceRestartEvents(ts))
			must.False(t, ts.Failed, must.Sprint("with no restart attempts left, the restart failed the task"))
		})
	}
}
