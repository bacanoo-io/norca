// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package devicemanager

import (
	"context"
	"errors"
	"fmt"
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
	"github.com/bacanoo-io/norca/norca/plugins/device"
	log "github.com/hashicorp/go-hclog"
	plugin "github.com/hashicorp/go-plugin"
	"github.com/shoenig/test/must"
)

// unsteady is a device plugin whose calls the test can make fail. It sends one of the
// answers a second.
type unsteady struct {
	start   func(call int) error
	answers func(call int) []*device.FingerprintResponse
	open    error
	stats   func(call int) *device.StatsResponse

	mu                               sync.Mutex
	starts, kills, calls, statsCalls int
	groups                           []int
}

func (u *unsteady) read(count *int) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return *count
}

func (u *unsteady) nodeGroups() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.groups) == 0 {
		return -1
	}
	return u.groups[len(u.groups)-1]
}

func (u *unsteady) run(t *testing.T, exited bool) *manager {
	info := pluginInfoResponse("nvidia")
	p := &device.MockDevicePlugin{
		MockPlugin: &base.MockPlugin{PluginInfoF: base.StaticInfo(info), ConfigSchemaF: base.TestConfigSchema(), SetConfigF: base.NoopSetConfig()},
		ReserveF:   deviceReserveFn,
		FingerprintF: func(ctx context.Context) (<-chan *device.FingerprintResponse, error) {
			u.mu.Lock()
			defer u.mu.Unlock()
			u.calls++
			if u.open != nil {
				return nil, u.open
			}
			ch := make(chan *device.FingerprintResponse)
			answers := u.answers(u.calls)
			go func() {
				for _, answer := range answers {
					select {
					case ch <- answer:
						time.Sleep(time.Second)
					case <-ctx.Done():
						return
					}
				}
			}()
			return ch, nil
		},
		StatsF: func(context.Context, time.Duration) (<-chan *device.StatsResponse, error) {
			u.mu.Lock()
			defer u.mu.Unlock()
			u.statsCalls++
			ch := make(chan *device.StatsResponse, 1)
			if u.stats != nil {
				ch <- u.stats(u.statsCalls)
			}
			return ch, nil
		},
	}
	cat := &loader.MockCatalog{
		CatalogF: func() map[string][]*base.PluginInfoResponse {
			return map[string][]*base.PluginInfoResponse{base.PluginTypeDevice: {info}}
		},
		DispenseF: func(string, string, *base.AgentConfig, log.Logger) (loader.PluginInstance, error) {
			u.mu.Lock()
			defer u.mu.Unlock()
			u.starts++
			if u.start != nil {
				if err := u.start(u.starts); err != nil {
					return nil, err
				}
			}
			return &loader.MockInstance{
				KillF:           func() { u.mu.Lock(); defer u.mu.Unlock(); u.kills++ },
				ReattachConfigF: func() (*plugin.ReattachConfig, bool) { return nil, false },
				PluginF:         func() any { return p },
				ExitedF:         func() bool { return exited },
				ApiVersionF:     func() string { return device.ApiVersion010 },
			}, nil
		},
	}
	logger := testlog.HCLogger(t)
	m := New(&Config{Logger: logger, Loader: cat, PluginConfig: &base.AgentConfig{}, StatsInterval: time.Second, State: state.NewMemDB(logger),
		Updater: func(d []*structs.NodeDeviceResource) {
			u.mu.Lock()
			defer u.mu.Unlock()
			u.groups = append(u.groups, len(d))
		}})
	m.Run()
	return m
}

func good(int) []*device.FingerprintResponse {
	return []*device.FingerprintResponse{{Devices: []*device.DeviceGroup{nvidiaDeviceGroup}}}
}

func failing(err error) func(int) []*device.FingerprintResponse {
	return func(int) []*device.FingerprintResponse { return []*device.FingerprintResponse{{Error: err}} }
}

// The devices are back some time after an error of the plugin, or a device that is not
// valid.
func TestManager_OneError(t *testing.T) {
	ci.Parallel(t)
	for name, bad := range map[string]*device.FingerprintResponse{
		"error":   {Error: errors.New("timeout")},
		"invalid": {Devices: []*device.DeviceGroup{{Name: "x"}}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				u := &unsteady{
					answers: func(call int) []*device.FingerprintResponse {
						if call == 1 {
							return append(good(call), bad)
						}
						return good(call)
					},
					stats: func(call int) *device.StatsResponse {
						if call == 1 {
							return &device.StatsResponse{Error: errors.New("timeout")}
						}
						return &device.StatsResponse{Groups: []*device.DeviceGroupStats{nvidiaDeviceGroupStats}}
					},
				}
				m := u.run(t, false)
				defer synctest.Wait()
				defer m.Shutdown()
				time.Sleep(500 * time.Millisecond)
				must.Eq(t, 1, u.nodeGroups())
				time.Sleep(time.Second)
				must.Eq(t, 0, u.nodeGroups())
				time.Sleep(time.Minute)
				must.Eq(t, 1, u.nodeGroups())
				must.Eq(t, 0, u.read(&u.kills))
				must.Len(t, 1, m.AllStats())
			})
		})
	}
}

// A plugin that does not start is tried again, and the node does not wait for it.
func TestManager_FirstStartFails(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		u := &unsteady{answers: good, start: func(call int) error {
			if call == 1 {
				return errors.New("resource temporarily unavailable")
			}
			return nil
		}}
		m := u.run(t, false)
		defer synctest.Wait()
		defer m.Shutdown()
		begin := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
		defer cancel()
		<-m.WaitForFirstFingerprint(ctx)
		must.Less(t, time.Second, time.Since(begin))
		time.Sleep(time.Minute)
		must.Eq(t, 1, u.nodeGroups())
	})
}

// A plugin that ends after each start is started less and less often.
func TestManager_PluginEndsAfterStart(t *testing.T) {
	ci.Parallel(t)
	synctest.Test(t, func(t *testing.T) {
		u := &unsteady{
			answers: failing(bstructs.ErrPluginShutdown),
		}
		m := u.run(t, true)
		defer synctest.Wait()
		defer m.Shutdown()
		time.Sleep(10 * time.Minute)
		m.Shutdown()
		synctest.Wait()
		must.Between(t, 4, u.read(&u.starts), 20)
	})
}

// A plugin that the operator has turned off is not asked again. The error of an external
// plugin has only the text.
func TestManager_PluginDisabled(t *testing.T) {
	ci.Parallel(t)
	for _, u := range []*unsteady{
		{open: device.ErrPluginDisabled},
		{answers: failing(fmt.Errorf("rpc error: code = Unknown desc = %s", device.ErrPluginDisabled))},
	} {
		synctest.Test(t, func(t *testing.T) {
			m := u.run(t, false)
			defer synctest.Wait()
			defer m.Shutdown()
			time.Sleep(10 * time.Minute)
			must.Eq(t, 1, u.read(&u.calls))
			must.Eq(t, 1, u.read(&u.kills))
		})
	}
}
