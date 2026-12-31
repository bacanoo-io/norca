// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"context"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt/virttest"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

var steps = []string{"remove-old", "disk", "network", "seed", "define", "start", "return"}

func TestStart_EachStepFails(t *testing.T) {
	ci.Parallel(t)
	for i, name := range steps {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, h *host) {
				a := newAgent(t, h)
				var done []string
				a.step = func(step string) error {
					done = append(done, step)
					if step == name {
						return errTest
					}
					return nil
				}
				cfg := newConfig(t, h)
				must.NoError(t, a.PrepareImage(t.Context(), imageRequest(cfg)))
				_, _, err := a.StartTask(cfg)
				must.ErrorIs(t, err, errTest)
				must.True(t, structs.IsRecoverable(err))
				must.Eq(t, steps[:i+1], done)
				if name == "remove-old" {
					a.releaseImage(vmOf(cfg)) // nothing of this start was made yet
				}
				h.mustBeClean(t)
				must.ErrorIs(t, a.StopTask(cfg.ID, 0, ""), drivers.ErrTaskNotFound)

				// The next try works.
				a.step = func(string) error { return nil }
				a.start(cfg)
				must.True(t, h.Alive(vmOf(cfg)))
			})
		})
	}
}

func imageRequest(cfg *drivers.TaskConfig) *drivers.ImageRequest {
	return &drivers.ImageRequest{AllocID: cfg.AllocID, Task: cfg.Name, Config: map[string]any{
		"image": "public/debian-13", "image_digest": testDigest, "root_size": "20GiB", "pool": "local",
	}, Progress: func(string) {}}
}

// The calls of the hypervisor and the network fail, and not only what is before them.
func TestStart_HostFails(t *testing.T) {
	ci.Parallel(t)
	for call, fail := range map[string]func(*host, error){
		"Define":  func(h *host, err error) { h.Fail("Define", err) },
		"Start":   func(h *host, err error) { h.Fail("Start", err) },
		"Connect": func(h *host, err error) { h.net.Fail("Connect", err) },
		"NewRootDisk": func(h *host, err error) {
			h.disks.fail = func(call string) error {
				if call == "NewRootDisk" {
					return err
				}
				return nil
			}
		},
	} {
		t.Run(call, func(t *testing.T) {
			bubble(t, func(t *testing.T, h *host) {
				a := newAgent(t, h)
				fail(h, errTest)
				_, _, err := a.StartTask(newConfig(t, h))
				must.ErrorIs(t, err, errTest)
				must.True(t, structs.IsRecoverable(err))
				h.mustBeClean(t)
			})
		})
	}
}

// An error that is the same at the next try keeps its mark.
func TestStart_LastingError(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		h.net.Fail("Connect", structs.NewRecoverableError(errTest, false))
		_, _, err := a.StartTask(newConfig(t, h))
		must.ErrorIs(t, err, errTest)
		must.False(t, structs.IsRecoverable(err))
	})
}

// The daemon carries the start out after the driver gave it up. Nobody may delete the disk
// before the VM is gone, and no VM may be left.
func TestStart_GivenUp(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		release := h.HangThenDo("Start")
		a.step = func(step string) error {
			if step == "start" {
				h.Fail("Remove", errTest)
			}
			return nil
		}
		begin := time.Now()
		_, _, err := a.StartTask(cfg)
		must.ErrorIs(t, err, context.DeadlineExceeded)
		must.Less(t, 5*time.Minute, time.Since(begin))
		must.SliceLen(t, 1, h.disks.owners(), must.Sprint("the disk went before the VM"))

		// The next start does not run beside it.
		_, _, err = a.StartTask(cfg)
		must.ErrorIs(t, err, errTest)
		must.True(t, structs.IsRecoverable(err))

		events, err := h.Events(t.Context())
		must.NoError(t, err)
		release()
		must.Eq(t, virt.PhaseRunning, (<-events).State.Phase)
		h.Fail("Remove", nil)
		pass(2 * a.times.list)
		h.mustBeClean(t)
	})
}

func TestStart_SpecOfTheExample(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		h.disks.shared = true
		cfg := newConfig(t, h)
		must.NoError(t, os.MkdirAll(cfg.Resources.LinuxResources.CpusetCgroupPath, 0o755))
		must.NoError(t, os.WriteFile(filepath.Join(cfg.Resources.LinuxResources.CpusetCgroupPath, "cpuset.cpus"), []byte("0-2\n"), 0o644))
		a.start(cfg)

		id := vmOf(cfg)
		card := h.net.Connections()[0]
		must.Eq(t, &virt.Spec{
			ID: id,
			Owner: virt.Owner{Cluster: "cluster", NodeID: "node", Namespace: "prod", JobID: "ci-runner",
				AllocID: cfg.AllocID, Task: "vm", Start: cfg.ID},
			VCPUs:       2,
			CPU:         virt.CPU{Weight: 1250, Shared: []int{0, 1, 2}}, // 1000 of 8000 MHz
			MemoryBytes: 3981 << 20,
			LimitBytes:  (4096 + 256) << 20,
			Firmware:    virt.FirmwareUEFI,
			Disks: []virt.Disk{
				{Name: "root", Path: h.disks.disks[string(id)], Base: filepath.Join(h.disks.dir, "base.qcow2"), Format: "qcow2"},
				{Name: "seed", Path: filepath.Join(h.runDir, cfg.AllocID, string(id)+".seed"), Format: "raw", ReadOnly: true},
			},
			Cards:      []virt.Card{card.Card},
			GuestAgent: true,
			Options:    map[string]string{"machine": "fake-2.0"},
		}, h.Spec(id))

		mac := card.Config.MAC
		card.Config.MAC = ""
		must.Eq(t, virt.CardConfig{
			ID: id, Name: "main", Mode: virt.CardTranslated, Network: "/run/netns/" + cfg.AllocID, Interface: "eth0",
			Addresses: []netip.Prefix{netip.MustParsePrefix("172.26.64.9/32")},
			DNS:       []netip.Addr{netip.MustParseAddr("192.0.2.53")}, Search: []string{"example.com"},
			Hostname: "ci-runner-2",
		}, card.Config)
		must.RegexMatch(t, regexpMAC, mac)
	})
}

func TestStart_Choices(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h, func(cfg *drivers.TaskConfig, c *TaskConfig) {
			c.VCPUs, c.Agent, c.Firmware = 0, false, "bios"
			c.QEMU = &struct {
				Machine string `codec:"machine"`
			}{"pc-q35-7.2"}
			cfg.Resources.NomadResources.Cpu.ReservedCores = []uint16{3, 5}
			cfg.NetworkIsolation.NetworkStatus = &drivers.NetworkStatus{Mode: "cni/lan", Interface: "eth0",
				Addresses: []string{"fd00::9", "10.0.0.9"}}
			cfg.DNS = &drivers.DNSConfig{Servers: []string{"10.0.0.53"}}
		})
		a.start(cfg)
		spec := h.Spec(vmOf(cfg))
		must.Eq(t, 2, spec.VCPUs)
		must.Eq(t, []int{3, 5}, spec.CPU.Dedicated)
		must.Eq(t, virt.FirmwareBIOS, spec.Firmware)
		must.False(t, spec.GuestAgent)
		must.Eq(t, map[string]string{"machine": "pc-q35-7.2"}, spec.Options)

		// The network of the operator knows another MAC than the driver asked for.
		card := h.net.Connections()[0]
		must.Eq(t, virt.CardDirect, card.Config.Mode)
		must.NotEq(t, card.Config.MAC, card.Card.MAC)
		must.Eq(t, card.Card.MAC, spec.Cards[0].MAC)
		must.Eq(t, []netip.Addr{netip.MustParseAddr("10.0.0.53")}, card.Config.DNS)
		must.Eq(t, []string{"example.com"}, card.Config.Search)
		data, err := os.ReadFile(spec.Disks[1].Path)
		must.NoError(t, err)
		addresses, router := virttest.IPv6Of(&card.Config)
		for _, want := range []string{card.Card.MAC, addresses[0].String(), addresses[1].String(), "via: " + router.String()} {
			must.StrContains(t, string(data), want)
		}
	})
}

const regexpMACText = `^[0-9a-f][26ae](:[0-9a-f]{2}){5}$`

// Each start has a new disk, a new MAC and a new instance ID.
func TestStart_Again(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		mac := h.net.Connections()[0].Card.MAC
		seed, err := os.ReadFile(h.Spec(vmOf(cfg)).Disks[1].Path)
		must.NoError(t, err)

		// The client neither stopped nor destroyed the first one.
		result := a.wait(cfg.ID)
		again := cfg.Copy()
		again.ID = cfg.AllocID + "/vm/2"
		release := h.Hang("State")
		a.start(again)
		begin := time.Now()
		must.Eq(t, 1, mustEnd(t, result).ExitCode)
		must.Zero(t, time.Since(begin))
		release()
		must.Eq(t, again.ID, h.Spec(vmOf(cfg)).Owner.Start)
		must.NotEq(t, mac, h.net.Connections()[0].Card.MAC)
		next, err := os.ReadFile(h.Spec(vmOf(cfg)).Disks[1].Path)
		must.NoError(t, err)
		must.NotEq(t, instanceID(t, seed), instanceID(t, next))

		// What is left of the first one is not the second one.
		must.NoError(t, a.DestroyTask(cfg.ID, true))
		must.True(t, h.Alive(vmOf(cfg)))
		must.NoError(t, a.DestroyTask(again.ID, true))
		h.mustBeClean(t)
	})
}

func instanceID(t *testing.T, seed []byte) string {
	_, rest, found := strings.Cut(string(seed), `"instance-id":"`)
	must.True(t, found)
	return rest[:36]
}

func TestStart_DoesNotLogContent(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h, func(cfg *drivers.TaskConfig, c *TaskConfig) {
			cfg.Env["PASSWORD"] = "mark-of-env"
			cfg.Env["NOT-FOR-A-SHELL"] = "mark-of-name"
			c.UserData = "secrets/user-data"
		})
		secrets := filepath.Join(cfg.TaskDir().Dir, "secrets")
		must.NoError(t, os.WriteFile(filepath.Join(secrets, "user-data"), []byte("#cloud-config\npassword: mark-of-user\n"), 0o600))
		must.NoError(t, os.WriteFile(filepath.Join(secrets, "key"), []byte("mark-of-file"), 0o600))
		must.NoError(t, os.WriteFile(filepath.Join(secrets, "api.sock"), []byte("mark-of-socket"), 0o600))
		a.start(cfg)
		seed, err := os.ReadFile(h.Spec(vmOf(cfg)).Disks[1].Path)
		must.NoError(t, err)
		must.Eq(t, 1, strings.Count(string(seed), "mark-of-user"))
		must.Eq(t, 1, strings.Count(string(seed), "mark-of-file"))
		must.StrNotContains(t, string(seed), "mark-of-socket")

		told := strings.Join(a.told(), "\n")
		must.StrContains(t, told, `"NOT-FOR-A-SHELL"`)
		must.NoError(t, a.StopTask(cfg.ID, time.Minute, ""))
		must.NoError(t, a.DestroyTask(cfg.ID, true))

		// A start that fails says no more.
		must.NoError(t, os.WriteFile(filepath.Join(secrets, "user-data"), []byte("#cloud-config\n[mark-of-user\n"), 0o600))
		cfg.ID += "2"
		_, _, err = a.StartTask(cfg)
		must.Error(t, err)
		must.StrNotContains(t, h.log.String()+told+err.Error(), "mark-of")
	})
}

func TestStart_SeedRights(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		group := os.Getgid()
		h.group = func(context.Context) (int, error) { return group, nil }
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		path := h.Spec(vmOf(cfg)).Disks[1].Path
		must.Eq(t, filepath.Join(h.runDir, cfg.AllocID), filepath.Dir(path))
		secrets, err := os.ReadDir(filepath.Join(cfg.TaskDir().Dir, "secrets"))
		must.NoError(t, err)
		must.SliceEmpty(t, secrets)
		mustHaveMode(t, h.runDir, fs.ModeDir|0o711)
		mustHaveMode(t, filepath.Dir(path), fs.ModeDir|0o711)
		mustHaveMode(t, path, 0o640)
	})
	bubble(t, func(t *testing.T, h *host) { // the VMs have no group of their own
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		mustHaveMode(t, h.Spec(vmOf(cfg)).Disks[1].Path, 0o600)
	})
}

// What is wrong with the task is found before anything is made, and a new start is of no use.
func TestStart_WrongTask(t *testing.T) {
	ci.Parallel(t)
	type change = func(*drivers.TaskConfig, *TaskConfig)
	for name, tc := range map[string]struct {
		change change
		want   string
	}{
		"no digest":       {func(_ *drivers.TaskConfig, c *TaskConfig) { c.ImageDigest = "" }, "image_digest"},
		"no such file":    {func(_ *drivers.TaskConfig, c *TaskConfig) { c.UserData = "local/hidden" }, "config.user_data"},
		"path outside":    {func(_ *drivers.TaskConfig, c *TaskConfig) { c.UserData = "local/../../hidden" }, "config.user_data"},
		"no network":      {func(c *drivers.TaskConfig, _ *TaskConfig) { c.NetworkIsolation = nil }, "network"},
		"no address":      {func(c *drivers.TaskConfig, _ *TaskConfig) { c.NetworkIsolation.NetworkStatus = nil }, "network"},
		"network of host": {func(c *drivers.TaskConfig, _ *TaskConfig) { c.NetworkIsolation.NetworkStatus.Mode = "host" }, `"host"`},
		"resolver":        {func(c *drivers.TaskConfig, _ *TaskConfig) { c.DNS = &drivers.DNSConfig{Servers: []string{"hidden"}} }, "network.dns"},
		"little memory":   {func(c *drivers.TaskConfig, _ *TaskConfig) { c.Resources.NomadResources.Memory.MemoryMB = 64 }, "resources.memory"},
		"no processors":   {func(_ *drivers.TaskConfig, c *TaskConfig) { c.VCPUs = 0 }, "config.vcpus"},
		"many processors": {func(_ *drivers.TaskConfig, c *TaskConfig) { c.VCPUs = 1025 }, "config.vcpus must be a whole number from 1 to 1024"},
		"many cores": {func(c *drivers.TaskConfig, own *TaskConfig) {
			own.VCPUs, c.Resources.NomadResources.Cpu.ReservedCores = 0, make([]uint16, 1025)
		}, "resources.cores can be at most 1024 with a VM"},
		"large environment": {func(c *drivers.TaskConfig, _ *TaskConfig) {
			for i := range 30 {
				c.Env[fmt.Sprintf("HIDDEN_%d", i)] = strings.Repeat("hidden", 20<<10)
			}
		}, "environment"},
		"other processors": {func(c *drivers.TaskConfig, _ *TaskConfig) { c.Resources.NomadResources.Cpu.ReservedCores = []uint16{1} }, "resources.cores"},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, h *host) {
				a := newAgent(t, h)
				_, _, err := a.StartTask(newConfig(t, h, tc.change))
				must.ErrorContains(t, err, tc.want)
				must.StrNotContains(t, err.Error(), "hidden")
				must.False(t, structs.IsRecoverable(err))
				must.SliceNotContains(t, h.disks.calls, "NewRootDisk")
				must.Zero(t, h.Calls("Define"))
			})
		})
	}
}

// Without the hypervisor or the pools a start fails, and a new one can work.
func TestStart_NotOpen(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		isThere := make(chan struct{})
		h.group = func(context.Context) (int, error) {
			select {
			case <-isThere:
				return -1, nil
			default:
				return 0, errTest
			}
		}
		a := newAgent(t, h)
		_, _, err := a.StartTask(newConfig(t, h))
		must.ErrorIs(t, err, errTest)
		must.True(t, structs.IsRecoverable(err))
		must.Error(t, a.PrepareImage(t.Context(), imageRequest(newConfig(t, h))))

		// The end of the task ends the waiting.
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		must.ErrorIs(t, a.PrepareImage(ctx, imageRequest(newConfig(t, h))), context.DeadlineExceeded)

		close(isThere)
		a.start(newConfig(t, h))
	})
}

func TestPrepareImage(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		must.NoError(t, a.PrepareImage(t.Context(), imageRequest(cfg)))
		got := h.disks.images[0]
		must.Eq(t, string(vmOf(cfg)), got.Owner)
		must.Eq(t, testDigest, got.Digest)
		must.Eq(t, 20<<30, got.RootSize)
		must.Eq(t, "local", got.Pool)

		wrong := imageRequest(cfg)
		wrong.Config["root_size"] = "a lot"
		err := a.PrepareImage(t.Context(), wrong)
		must.ErrorContains(t, err, "root_size")
		marked := structs.Recoverable(nil)
		must.True(t, asRecoverable(err, &marked) && !marked.IsRecoverable())
	})
}

// At most two VMs start at a time, and a VM that is to stop does not wait for them.
func TestStart_Queue(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		running := newConfig(t, h)
		a.start(running)
		before := h.Calls("Start")
		h.Late("Start", 10*time.Second)
		done := make(chan error, 5)
		for range 5 {
			cfg := newConfig(t, h)
			go func() {
				_, _, err := a.StartTask(cfg)
				done <- err
			}()
		}
		pass(time.Second)
		must.Eq(t, before+2, h.Calls("Start"))
		begin := time.Now()
		must.NoError(t, a.StopTask(running.ID, time.Minute, ""))
		must.Less(t, 3*time.Second, time.Since(begin))
		for range 5 {
			must.NoError(t, <-done)
		}
	})
}

func TestHostname(t *testing.T) {
	ci.Parallel(t)
	long := strings.Repeat("a", 70)
	for _, tc := range []struct{ job, index, want string }{
		{"ci-runner", "2", "ci-runner-2"},
		{"ci-runner", "", "ci-runner"},
		{"Web/periodic-17", "0", "web-periodic-17-0"},
		{"été", "1", "t-1"},
		{"--", "1", "vm-1"},
		{long, "12", long[:60] + "-12"},
		{long[:59] + "-bbbb", "123", long[:59] + "-123"},
		{"web", "no\nnumber", "web"},
	} {
		got := hostname(&drivers.TaskConfig{JobName: tc.job, Env: map[string]string{"NORCA_ALLOC_INDEX": tc.index}})
		must.Eq(t, tc.want, got)
		must.LessEq(t, 63, len(got))
	}
}

func TestGuestEnv(t *testing.T) {
	ci.Parallel(t)
	must.Eq(t, map[string]string{"A": "b", "NORCA_TASK_DIR": "/etc/norca/local", "NORCA_SECRETS_DIR": "/etc/norca/secrets"},
		guestEnv(map[string]string{"A": "b", "NORCA_TASK_DIR": "/x/local", "NORCA_SECRETS_DIR": "/x/secrets", "NORCA_ALLOC_DIR": "/x/alloc"}))
}

func TestNewMAC(t *testing.T) {
	ci.Parallel(t)
	seen := map[string]bool{}
	for range 200 { // the address is random, and one alone can be right by chance
		mac := newMAC()
		must.RegexMatch(t, regexpMAC, mac)
		seen[mac] = true
	}
	must.MapLen(t, 200, seen)
}

// Two tasks of an allocation have one directory. One of them ends while the other starts.
func TestCreateIn_WhileTheDirectoryGoes(t *testing.T) {
	ci.Parallel(t)
	d := New(t.Context(), hclog.NewNullLogger(), nil)
	dir := filepath.Join(t.TempDir(), "alloc")
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				d.removeDir(dir)
			}
		}
	}()
	defer func() { close(stop); <-stopped }()
	for range 300 {
		file, err := d.createIn(dir, "x.seed")
		must.NoError(t, err)
		must.NoError(t, file.Close())
		must.NoError(t, os.Remove(file.Name()))
	}
}

// The user is told which variables the guest does not get, and never what is in them.
// The event goes into the state of the servers, so it does not grow with the environment.
func TestStart_TellsWhatIsLeftOut(t *testing.T) {
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		a.start(newConfig(t, h, func(c *drivers.TaskConfig, _ *TaskConfig) {
			c.Env["KEYSTORE"] = "s3cret\xff"
			c.Env["a.b\nx"] = "s3cret"
			c.Env["BIG"] = strings.Repeat("s3cret", 128<<10)
			for i := range 100 {
				c.Env[fmt.Sprintf("z-%03d", i)] = "s3cret"
			}
		}))
		told := strings.Join(a.told(), "\n")
		must.StrContains(t, told, `systemd cannot take them: "BIG", "KEYSTORE", "a.b\nx", "z-000"`)
		must.StrContains(t, told, `"z-006" and 93 more`)
		must.StrNotContains(t, told, "z-007")
		must.StrNotContains(t, told, "RUNNER_POOL")
		must.StrNotContains(t, told+h.log.String(), "s3cret")
	})
}
