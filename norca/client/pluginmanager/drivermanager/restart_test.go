// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drivermanager

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/loader"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	bstructs "github.com/bacanoo-io/norca/norca/plugins/base/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dtu "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
	log "github.com/hashicorp/go-hclog"
	plugin "github.com/hashicorp/go-plugin"
	"github.com/shoenig/test/must"
)

// unsteady is a driver plugin whose calls the test can make fail.
type unsteady struct {
	start, fingerprint, events func(call int) error

	mu                               sync.Mutex
	starts, fingerprints, eventCalls int
	infos                            []*structs.DriverInfo
}

func (u *unsteady) read(count *int) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return *count
}

func (u *unsteady) call(count *int, fail func(int) error) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	*count++
	if fail == nil {
		return nil
	}
	return fail(*count)
}

func (u *unsteady) healthy() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.infos) > 0 && u.infos[len(u.infos)-1].Healthy
}

// run starts a manager with the plugin. exited is what the plugin says of its process.
func (u *unsteady) run(t *testing.T, exited bool) *manager {
	drv := &dtu.MockDriver{
		FingerprintF: func(context.Context) (<-chan *drivers.Fingerprint, error) {
			ch := make(chan *drivers.Fingerprint, 1)
			switch err := u.call(&u.fingerprints, u.fingerprint); {
			case errors.Is(err, bstructs.ErrPluginShutdown):
				ch <- &drivers.Fingerprint{Err: err}
				close(ch)
			case err != nil:
				return nil, err
			default:
				ch <- &drivers.Fingerprint{Health: drivers.HealthStateHealthy}
			}
			return ch, nil
		},
		TaskEventsF: func(context.Context) (<-chan *drivers.TaskEvent, error) {
			ch := make(chan *drivers.TaskEvent)
			err := u.call(&u.eventCalls, u.events)
			if errors.Is(err, bstructs.ErrPluginShutdown) {
				close(ch)
				return ch, nil
			}
			return ch, err
		},
	}
	cat := mockCatalog(map[string]drivers.DriverPlugin{"mock": drv})
	cat.DispenseF = func(string, string, *base.AgentConfig, log.Logger) (loader.PluginInstance, error) {
		if err := u.call(&u.starts, u.start); err != nil {
			return nil, err
		}
		return &loader.MockInstance{
			KillF:           func() {},
			ReattachConfigF: func() (*plugin.ReattachConfig, bool) { return nil, false },
			PluginF:         func() any { return drv },
			ExitedF:         func() bool { return exited },
			ApiVersionF:     func() string { return "0.1.0" },
		}, nil
	}
	m := New(&Config{Logger: testlog.HCLogger(t), Loader: cat, PluginConfig: &base.AgentConfig{},
		EventHandlerFactory: noopEventHandlerFactory, State: state.NoopDB{},
		Updater: func(_ string, info *structs.DriverInfo) {
			u.mu.Lock()
			defer u.mu.Unlock()
			u.infos = append(u.infos, info)
		}})
	m.Run()
	return m
}

func failOnce(call int) error {
	if call == 1 {
		return errors.New("resource temporarily unavailable")
	}
	return nil
}

func ended(int) error { return bstructs.ErrPluginShutdown }

// A plugin whose first start or first call fails is tried again. The node does not wait
// for that.
func TestManager_FirstTryFails(t *testing.T) {
	ci.Parallel(t)
	for name, u := range map[string]*unsteady{
		"start":       {start: failOnce},
		"fingerprint": {fingerprint: failOnce},
		"events":      {events: failOnce},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := u.run(t, false)
				defer synctest.Wait()
				defer m.Shutdown()
				begin := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
				defer cancel()
				<-m.WaitForFirstFingerprint(ctx)
				must.Less(t, time.Second, time.Since(begin))
				time.Sleep(time.Minute)
				must.True(t, u.healthy())
				must.Less(t, 4, u.read(&u.eventCalls))
				must.GreaterEq(t, 1, u.read(&u.eventCalls))
			})
		})
	}
}

// The agent can be shut down while no call of a driver has worked yet.
func TestManager_ShutdownWithoutStreams(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		always := func(int) error { return errors.New("no") }
		m := (&unsteady{fingerprint: always, events: always}).run(t, false)
		synctest.Wait()
		m.Shutdown()
		synctest.Wait()
	})
}

// A plugin that ends after each start is started less and less often.
func TestManager_PluginEndsAfterStart(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		u := &unsteady{fingerprint: ended, events: ended}
		m := u.run(t, true)
		defer synctest.Wait()
		defer m.Shutdown()
		time.Sleep(10 * time.Minute)
		m.Shutdown()
		synctest.Wait()
		must.Between(t, 6, u.read(&u.starts), 40)
		must.False(t, u.healthy())
	})
}

// No plugin is started after the shutdown: nothing would end it.
func TestManager_DispenseAfterShutdown(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		u := &unsteady{}
		m := u.run(t, true)
		defer synctest.Wait()
		defer m.Shutdown()
		synctest.Wait()
		m.Shutdown()
		synctest.Wait()
		starts := u.read(&u.starts)
		_, err := m.Dispense("mock")
		must.Error(t, err)
		must.Eq(t, starts, u.read(&u.starts))
	})
}
