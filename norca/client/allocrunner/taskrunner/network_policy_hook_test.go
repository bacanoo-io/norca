// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"errors"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// Each start asks, and attaching to a task that runs does not.
func TestNetworkPolicyHook_Prestart(t *testing.T) {
	ci.Parallel(t)

	asked, running, answer := 0, false, error(nil)
	h := &networkPolicyHook{
		enforced: func() error { asked++; return answer },
		running:  func() bool { return running },
	}
	prestart := func() error {
		var resp interfaces.TaskPrestartResponse
		err := h.Prestart(t.Context(), &interfaces.TaskPrestartRequest{}, &resp)
		must.False(t, resp.Done)
		return err
	}
	must.NoError(t, prestart())
	answer = errors.New("no nftables")
	err := prestart()
	must.ErrorContains(t, err, "no nftables")
	must.True(t, structs.IsRecoverable(err))
	must.Eq(t, 2, asked)
	running = true
	must.NoError(t, prestart())
	must.Eq(t, 2, asked)
}

// The question comes after the work of all other hooks, which can take long.
func TestNetworkPolicyHook_IsLast(t *testing.T) {
	ci.Parallel(t)

	for _, driver := range []string{"mock_driver", "vm"} {
		alloc := mock.Alloc()
		task := alloc.Job.TaskGroups[0].Tasks[0]
		task.Driver = driver
		conf, cleanup := testTaskRunnerConfig(t, alloc, task.Name)
		defer cleanup()
		conf.DriverManager = imageDriverManager{Manager: conf.DriverManager}
		last := func() string {
			tr, err := NewTaskRunner(conf)
			must.NoError(t, err)
			return tr.runnerHooks[len(tr.runnerHooks)-1].Name()
		}
		must.NotEq(t, "network_policy", last()) // a task without the hook
		conf.NetworkPolicies = func() error { return nil }
		must.Eq(t, "network_policy", last(), must.Sprint(driver))
	}
}
