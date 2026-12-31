// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/drivers/vm/store"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt/virttest"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// next returns the attributes of the next fingerprint with those that the client keeps.
func next(t *testing.T, found <-chan *drivers.Fingerprint) (*drivers.Fingerprint, map[string]string) {
	t.Helper()
	fp, ok := <-found
	must.True(t, ok)
	attributes := map[string]string{}
	for name, value := range fp.Attributes {
		attributes[name] = value.GoString()
	}
	return fp, attributes
}

func TestFingerprint(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		h.config.MigrationAddress = "10.9.0.4"
		a := newAgent(t, h)
		found, err := a.Fingerprint(a.ctx)
		must.NoError(t, err)
		fp, attributes := next(t, found)
		must.Eq(t, drivers.HealthStateHealthy, fp.Health)
		must.Eq(t, "Healthy", fp.HealthDescription)
		first := map[string]string{
			"driver.vm.fake.version":                  "2.0",
			"driver.vm.network.bridge":                "1",
			"driver.vm.network.cni":                   "1",
			"unique.driver.vm.migration_address":      "10.9.0.4",
			"driver.vm.pool.local":                    "1",
			"unique.driver.vm.pool.local.total_bytes": "1000",
			"unique.driver.vm.pool.local.free_bytes":  "500",
		}
		must.Eq(t, first, attributes)

		// Less than a twentieth of the pool is nothing new, also in many small steps. More is.
		begin := time.Now()
		for _, tc := range []struct {
			free int64
			want string
		}{{460, "500"}, {451, "500"}, {450, "450"}, {490, "450"}, {500, "500"}} {
			h.disks.setSpace(store.PoolSpace{Name: "local", TotalBytes: 1000, FreeBytes: tc.free})
			_, attributes = next(t, found)
			must.Eq(t, tc.want, attributes["unique.driver.vm.pool.local.free_bytes"], must.Sprint(tc.free))
		}
		must.Eq(t, 5*30*time.Second, time.Since(begin))

		// A pool with another size is another pool.
		h.disks.setSpace(store.PoolSpace{Name: "local", TotalBytes: 1100, FreeBytes: 510})
		_, attributes = next(t, found)
		must.Eq(t, "510", attributes["unique.driver.vm.pool.local.free_bytes"])
		h.disks.setSpace(store.PoolSpace{Name: "local", TotalBytes: 1000, FreeBytes: 500})
		_, attributes = next(t, found)
		must.Eq(t, first, attributes)

		// While nobody answers, the node keeps what it said, and gets no VM.
		h.Lose()
		fp, attributes = next(t, found)
		must.Eq(t, drivers.HealthStateUnhealthy, fp.Health)
		must.StrContains(t, fp.HealthDescription, "does not answer")
		must.Eq(t, first, attributes)
		h.Return()

		h.SetCapabilities(&virt.Capabilities{Problem: "QEMU runs as root. Set a user for it."})
		fp, _ = next(t, found)
		must.Eq(t, drivers.HealthStateUnhealthy, fp.Health)
		must.Eq(t, "QEMU runs as root. Set a user for it.", fp.HealthDescription)

		// What the hypervisor cannot do any more goes from the node.
		h.SetCapabilities(&virt.Capabilities{Healthy: true, Attributes: map[string]string{"new": "1"}})
		fp, attributes = next(t, found)
		must.Eq(t, drivers.HealthStateHealthy, fp.Health)
		must.Eq(t, "", attributes["driver.vm.fake.version"])
		must.Eq(t, "1", attributes["driver.vm.new"])

		h.net.Fail("Check", errors.New("the kernel has no act_mirred"))
		fp, _ = next(t, found)
		must.Eq(t, drivers.HealthStateUnhealthy, fp.Health)
		must.StrContains(t, fp.HealthDescription, "act_mirred")
	})
}

// A program for the disks can be installed or removed while the agent runs.
func TestFingerprint_NoDiskProgram(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		h.format.Fail("Check", errors.New("qemu-img is missing: install it"))
		a := newAgent(t, h)
		found, err := a.Fingerprint(a.ctx)
		must.NoError(t, err)
		var fp *drivers.Fingerprint
		for range 3 {
			fp, _ = next(t, found)
			must.Eq(t, drivers.HealthStateUnhealthy, fp.Health)
			must.Eq(t, "no VM can have a disk here: qemu-img is missing: install it", fp.HealthDescription)
		}

		h.format.Fail("Check", nil)
		begin := time.Now()
		fp, first := next(t, found)
		must.Eq(t, drivers.HealthStateHealthy, fp.Health)
		must.Eq(t, "Healthy", fp.HealthDescription)
		must.LessEq(t, a.times.list, time.Since(begin))

		h.format.Fail("Check", errors.New("qemu-img is missing: install it"))
		fp, attributes := next(t, found)
		must.Eq(t, drivers.HealthStateUnhealthy, fp.Health)
		must.Eq(t, first, attributes)

		// A program that hangs does not hold up the fingerprint.
		h.format.Fail("Check", nil)
		defer h.format.Hang("Check")()
		fp, _ = next(t, found)
		must.Eq(t, drivers.HealthStateUnhealthy, fp.Health)
		must.StrContains(t, fp.HealthDescription, context.DeadlineExceeded.Error())
	})
}

// One pool that is away does not stop the VMs of the others.
func TestFingerprint_Pools(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		away := store.PoolSpace{Name: "fast", Problem: "it is not mounted"}
		h.disks.setSpace(away, store.PoolSpace{Name: "local", TotalBytes: 1000, FreeBytes: 500})
		sent := map[string]string{}
		fp := a.fingerprint(t.Context(), sent)
		must.Eq(t, drivers.HealthStateHealthy, fp.Health)
		must.StrContains(t, fp.HealthDescription, `"fast" cannot be used: it is not mounted`)
		must.MapNotContainsKey(t, sent, "unique.driver.vm.pool.fast.free_bytes")
		must.MapNotContainsKey(t, sent, "driver.vm.pool.fast")
		must.Eq(t, "1", sent["driver.vm.pool.local"])

		// Jobs can name a pool as long as it can be used.
		h.disks.setSpace(store.PoolSpace{Name: "fast", TotalBytes: 1000}, store.PoolSpace{Name: "local", Problem: "it is not mounted"})
		a.fingerprint(t.Context(), sent)
		must.Eq(t, "1", sent["driver.vm.pool.fast"])
		must.Eq(t, "", sent["driver.vm.pool.local"]) // the client deletes it

		h.disks.setSpace(away)
		fp = a.fingerprint(t.Context(), sent)
		must.Eq(t, drivers.HealthStateUnhealthy, fp.Health)
		must.StrContains(t, fp.HealthDescription, "not mounted")
	})
}

func TestFingerprint_NotOpen(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		var works atomic.Bool
		h.group = groupWhen(&works)
		a := newAgent(t, h)
		found, failed := a.Fingerprint(a.ctx)
		must.NoError(t, failed)
		begin := time.Now()
		for range 20 {
			fp, _ := next(t, found)
			must.Eq(t, drivers.HealthStateUnhealthy, fp.Health)
			must.StrContains(t, fp.HealthDescription, errTest.Error())
			must.MapEmpty(t, fp.Attributes)
		}
		must.Eq(t, 19*a.times.again, time.Since(begin), must.Sprint("the reason at the node is an old one"))
		must.Eq(t, 1, strings.Count(h.log.String(), errTest.Error()), must.Sprint("the log says it again and again"))

		// A node that is ready does not wait for the next half minute.
		works.Store(true)
		begin = time.Now()
		for fp, _ := next(t, found); fp.Health != drivers.HealthStateHealthy; fp, _ = next(t, found) {
		}
		must.LessEq(t, a.times.again, time.Since(begin))
	})
}

// The pools open while the host is looked at, and the look does not have them. The next one
// comes at once.
func TestFingerprint_OpensDuringALook(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		var works atomic.Bool
		h.group = groupWhen(&works)
		a := newAgent(t, h)
		release := h.Hang("Capabilities")
		found, err := a.Fingerprint(a.ctx)
		must.NoError(t, err)
		synctest.Wait()
		works.Store(true)
		<-a.allOpen
		release()
		fp, _ := next(t, found)
		must.Eq(t, drivers.HealthStateUnhealthy, fp.Health)
		begin := time.Now()
		fp, _ = next(t, found)
		must.Eq(t, drivers.HealthStateHealthy, fp.Health)
		must.Zero(t, time.Since(begin))

		// After that it is every half minute again.
		_, _ = next(t, found)
		must.Eq(t, a.times.list, time.Since(begin))
	})
}

// groupWhen is a host that does not know the group of the VMs until works is set.
func groupWhen(works *atomic.Bool) func(context.Context) (int, error) {
	return func(context.Context) (int, error) {
		if works.Load() {
			return -1, nil
		}
		return 0, errTest
	}
}

// A client whose state was lost has a new node ID, and nobody else sees its old VMs.
func TestFingerprint_OtherNode(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		_, err := a.NodeVMs(t.Context())
		must.NoError(t, err)
		old := virt.Info{ID: "norca-old-vm", Owner: virt.Owner{NodeID: "old"}}
		h.SetOthers(old, old, old, old, old)
		pass(2 * a.times.list)
		fp := a.fingerprint(t.Context(), map[string]string{})
		must.Eq(t, drivers.HealthStateHealthy, fp.Health)
		must.StrContains(t, fp.HealthDescription, "norca-old-vm")
		must.Eq(t, 3, strings.Count(fp.HealthDescription, "norca-old-vm"))
		must.StrContains(t, fp.HealthDescription, "and 2 more")
		must.StrContains(t, h.log.String(), "norca-old-vm")
		must.Zero(t, h.Calls("PowerOff"))
	})
}

// While the driver is off it touches nothing, and nothing of it runs but the fingerprint.
func TestDriver_Off(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		ctx, cancel := context.WithCancel(t.Context())
		d := New(ctx, hclog.NewNullLogger(), func(*Config, hclog.Logger) (*Host, error) {
			t.Error("the host was opened")
			return nil, errTest
		})
		d.runningVMs = func() ([]virt.VMID, error) { return nil, nil }
		config := &base.Config{AgentConfig: &base.AgentConfig{Driver: &base.ClientDriverConfig{NodeID: "node", StateDir: "/state"}}}
		must.NoError(t, base.MsgPackEncode(&config.PluginConfig, &Config{Pools: map[string]PoolConfig{"../": {}}}))
		must.NoError(t, d.SetConfig(config))

		found, err := d.Fingerprint(ctx)
		must.NoError(t, err)
		fp, attributes := next(t, found)
		must.Eq(t, drivers.HealthStateUndetected, fp.Health)
		must.MapEmpty(t, attributes)
		events, err := d.TaskEvents(ctx)
		must.NoError(t, err)
		select {
		case <-found:
			t.Fatal("the fingerprint ended, or said something new")
		case <-events:
			t.Fatal("the events ended")
		case <-time.After(time.Hour):
		}

		vms, err := d.NodeVMs(ctx)
		must.NoError(t, err)
		must.SliceEmpty(t, vms)
		cfg := newConfig(t, h)
		_, _, err = d.StartTask(cfg)
		must.ErrorContains(t, err, "not enabled")
		must.Error(t, d.RecoverTask(&drivers.TaskHandle{Version: handleVersion, Config: cfg}))
		_, err = d.StopLeftover(ctx, drivers.NewTaskStart(cfg), 0, "")
		must.ErrorIs(t, err, drivers.ErrLeftoverUnknown)

		cancel()
		_, ok := <-events
		must.False(t, ok)
		synctest.Wait()
	})
}

// The VMs of a driver that was turned off go on, and use what the servers give to others.
func TestDriver_OffWithVMs(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		var running atomic.Pointer[[]virt.VMID]
		var unread atomic.Bool
		running.Store(&[]virt.VMID{"norca-a", "norca-b", "norca-c", "norca-d"})
		log := hclog.New(&hclog.LoggerOptions{Output: h.log})
		d := New(t.Context(), log, func(*Config, hclog.Logger) (*Host, error) { return nil, errTest })
		d.runningVMs = func() ([]virt.VMID, error) {
			if unread.Load() {
				return nil, errTest
			}
			return *running.Load(), nil
		}
		found, err := d.Fingerprint(t.Context())
		must.NoError(t, err)
		fp, attributes := next(t, found)
		must.Eq(t, drivers.HealthStateUndetected, fp.Health)
		must.MapEmpty(t, attributes)
		for _, text := range []string{"disabled", "4 VMs", "norca-a, norca-b, norca-c and 1 more", "drain"} {
			must.StrContains(t, fp.HealthDescription, text)
		}
		must.StrNotContains(t, fp.HealthDescription, "norca-d")
		must.StrContains(t, h.log.String(), "norca-d")

		quiet := func(d time.Duration) {
			t.Helper()
			select {
			case fp := <-found:
				t.Fatalf("it says something new: %s", fp.HealthDescription)
			case <-time.After(d):
			}
		}
		quiet(10 * time.Minute)
		must.Eq(t, 1, strings.Count(h.log.String(), "norca-a"))

		unread.Store(true)
		fp, _ = next(t, found)
		must.StrContains(t, fp.HealthDescription, errTest.Error())
		unread.Store(false)
		running.Store(&[]virt.VMID{"norca-b"})
		fp, _ = next(t, found)
		must.StrContains(t, fp.HealthDescription, "norca-b")
		must.StrNotContains(t, fp.HealthDescription, "norca-a")

		// They have ended.
		running.Store(new([]virt.VMID))
		fp, _ = next(t, found)
		must.Eq(t, "disabled", fp.HealthDescription)
		quiet(time.Hour)
	})
}

// A second config does not open the host again.
func TestSetConfig_Again(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		a.Driver.open = func(*Config, hclog.Logger) (*Host, error) {
			t.Error("the host was opened again")
			return nil, errTest
		}
		config := &base.Config{AgentConfig: &base.AgentConfig{Driver: &base.ClientDriverConfig{NodeID: "node", StateDir: "/state"}}}
		must.NoError(t, base.MsgPackEncode(&config.PluginConfig, &h.config))
		must.NoError(t, a.SetConfig(config))
		pass(time.Minute)
	})
}

// The hypervisor cannot be opened at first, and the agent of the second one ends before it can.
func TestDriver_HostOpensLater(t *testing.T) {
	ci.Parallel(t)
	for name, works := range map[string]bool{"opens": true, "never": false} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, h *host) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				begin := time.Now()
				d := New(ctx, hclog.NewNullLogger(), func(*Config, hclog.Logger) (*Host, error) {
					if !works || time.Since(begin) < time.Minute {
						return nil, errTest
					}
					return &Host{Hypervisor: h.Fake, Disks: h.format, Network: h.net, RunDir: h.runDir, Group: h.group}, nil
				})
				d.openDisks = func(*Config, *Host, int, hclog.Logger) (disks, error) { return h.disks, nil }
				config := &base.Config{AgentConfig: &base.AgentConfig{Driver: &base.ClientDriverConfig{NodeID: "node", StateDir: "/state"}}}
				must.NoError(t, base.MsgPackEncode(&config.PluginConfig, &h.config))
				must.NoError(t, d.SetConfig(config))
				fp := d.fingerprint(ctx, map[string]string{})
				must.Eq(t, drivers.HealthStateUnhealthy, fp.Health)
				pass(2 * time.Minute)
				fp = d.fingerprint(ctx, map[string]string{})
				must.Eq(t, works, fp.Health == drivers.HealthStateHealthy, must.Sprint(fp.HealthDescription))
				cancel()
				d.work.Wait()
				must.Eq(t, works, h.disks.closed)
			})
		})
	}
}

func TestDriver_ClosesTheHost(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		closed := 0
		a.opened().Close = func() { closed++ }
		a.stop()
		must.Eq(t, 1, closed)
		must.True(t, h.disks.closed)
	})
}

func TestSetConfig(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		d := New(t.Context(), hclog.NewNullLogger(), nil)
		set := func(c *Config, agent *base.AgentConfig) error {
			config := &base.Config{AgentConfig: agent}
			must.NoError(t, base.MsgPackEncode(&config.PluginConfig, c))
			return d.SetConfig(config)
		}
		must.ErrorContains(t, set(&Config{Enabled: true}, nil), "a pool is needed")
		must.NoError(t, set(&h.config, nil)) // only a look at the plugin
		must.ErrorContains(t, set(&h.config, &base.AgentConfig{Driver: &base.ClientDriverConfig{NodeID: "node"}}), "state")
		must.False(t, d.isOn())
	})
}

func TestMigrationAddress(t *testing.T) {
	ci.Parallel(t)
	cards, err := net.Interfaces()
	must.NoError(t, err)
	for _, card := range cards {
		addresses, err := card.Addrs()
		must.NoError(t, err)
		want := ""
		for _, address := range addresses {
			if addr := netip.MustParsePrefix(address.String()).Addr(); addr.Is4() {
				want = addr.String()
				break
			}
		}
		got, err := migrationAddress(&Config{MigrationInterface: card.Name})
		must.Eq(t, want, got)
		must.Eq(t, want == "", err != nil)
		got, err = migrationAddress(&Config{MigrationInterface: card.Name, MigrationAddress: "192.0.2.1"})
		must.NoError(t, err)
		must.Eq(t, "192.0.2.1", got)
	}
	_, err = migrationAddress(&Config{MigrationInterface: "none"})
	must.ErrorContains(t, err, `"none"`)
}

func TestTaskStats(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		usages, err := a.TaskStats(t.Context(), cfg.ID, 10*time.Second)
		must.NoError(t, err)
		usage := <-usages
		must.Eq(t, 3981<<20, usage.ResourceUsage.MemoryStats.RSS)
		must.Eq(t, 3981<<19, usage.ResourceUsage.MemoryStats.Usage)
		must.Zero(t, usage.ResourceUsage.CpuStats.Percent)

		// A host that does not answer leaves a gap.
		h.Fail("Usage", errTest)
		pass(25 * time.Second)
		h.Fail("Usage", nil)
		begin := time.Now()
		must.NotNil(t, <-usages)
		must.Eq(t, 5*time.Second, time.Since(begin))
		h.End(vmOf(cfg), virt.ReasonShutdown)
		for range usages {
		}
		_, err = a.TaskStats(t.Context(), "none", time.Second)
		must.ErrorIs(t, err, drivers.ErrTaskNotFound)
	})
}

// What a guest does not say is what the host sees, and the time of the processors becomes a
// part of one.
func TestTaskStats_Values(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		h.hypervisor = &meter{Fake: h.Fake}
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		usages, err := a.TaskStats(t.Context(), cfg.ID, 10*time.Second)
		must.NoError(t, err)
		<-usages
		usage := (<-usages).ResourceUsage
		must.Eq(t, 50, usage.CpuStats.Percent)
		must.Eq(t, 100, usage.MemoryStats.RSS)
		must.Eq(t, 100, usage.MemoryStats.Usage)
	})
}

type meter struct {
	*virttest.Fake
	used time.Duration
}

func (m *meter) Usage(context.Context, virt.VMID) (*virt.Usage, error) {
	m.used += 5 * time.Second
	return &virt.Usage{CPUTime: m.used, HostBytes: 100}, nil
}
