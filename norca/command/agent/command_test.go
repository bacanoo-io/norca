// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bytes"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	clientconfig "github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	hclog "github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/version"
)

func TestCommand_Implements(t *testing.T) {
	ci.Parallel(t)
	var _ cli.Command = &Command{}
}

// What a server sends without a request can repeat the token of an earlier one. Not
// parallel, because the standard log belongs to the whole program.
func TestTakeStandardLog(t *testing.T) {
	output, prefix, flags := log.Writer(), log.Prefix(), log.Flags()
	t.Cleanup(func() { log.SetOutput(output); log.SetPrefix(prefix); log.SetFlags(flags) })

	var out bytes.Buffer
	takeStandardLog(hclog.NewInterceptLogger(&hclog.LoggerOptions{Name: "agent", Output: &out}))
	log.SetFlags(log.LstdFlags | log.Lmicroseconds) // as the agent does
	log.Print("[WARN] a line")
	log.Print(`Unsolicited response received on idle HTTP channel starting with "s3cret"`)
	must.StrContains(t, out.String(), "[WARN]  agent: a line")
	must.StrContains(t, out.String(), "Unsolicited response received on idle HTTP channel")
	must.StrNotContains(t, out.String(), "s3cret")
}

func TestCommand_Args(t *testing.T) {
	ci.Parallel(t)
	tmpDir := t.TempDir()

	type tcase struct {
		args   []string
		errOut string
	}
	tcases := []tcase{
		{
			[]string{},
			"Must specify either server, client or dev mode for the agent.",
		},
		{
			[]string{"-client", "-data-dir=" + tmpDir, "-bootstrap-expect=1"},
			"Bootstrap requires server mode to be enabled",
		},
		{
			[]string{"-data-dir=" + tmpDir, "-server", "-bootstrap-expect=1"},
			"WARNING: Bootstrap mode enabled!",
		},
		{
			[]string{"-data-dir=" + tmpDir, "-server", "-bootstrap-expect=2"},
			"Number of bootstrap servers should ideally be set to an odd number",
		},
		{
			[]string{"-server"},
			"Must specify \"data_dir\" config option or \"data-dir\" CLI flag",
		},
		{
			[]string{"-client", "-alloc-dir="},
			"Must specify the state, alloc dir, and plugin dir if data-dir is omitted.",
		},
		{
			[]string{"-client", "-data-dir=" + tmpDir, "-meta=invalid..key=inaccessible-value"},
			"Invalid Client.Meta key: invalid..key",
		},
		{
			[]string{"-client", "-data-dir=" + tmpDir, "-meta=.invalid=inaccessible-value"},
			"Invalid Client.Meta key: .invalid",
		},
		{
			[]string{"-client", "-data-dir=" + tmpDir, "-meta=invalid.=inaccessible-value"},
			"Invalid Client.Meta key: invalid.",
		},
		{
			[]string{"-client", "-node-pool=not@valid"},
			"Invalid node pool",
		},
	}
	for _, tc := range tcases {
		// Make a new command. We preemptively close the shutdownCh
		// so that the command exits immediately instead of blocking.
		ui := cli.NewMockUi()
		shutdownCh := make(chan struct{})
		close(shutdownCh)
		cmd := &Command{
			Version:    version.GetVersion(),
			Ui:         ui,
			ShutdownCh: shutdownCh,
		}

		// To prevent test failures on hosts whose hostname resolves to
		// a loopback address, we must append a bind address
		tc.args = append(tc.args, "-bind=169.254.0.1")
		if code := cmd.Run(tc.args); code != 1 {
			t.Fatalf("args: %v\nexit: %d\n", tc.args, code)
		}

		if expect := tc.errOut; expect != "" {
			out := ui.ErrorWriter.String()
			if !strings.Contains(out, expect) {
				t.Fatalf("expect to find %q\n\n%s", expect, out)
			}
		}
	}
}

func TestCommand_MetaConfigValidation(t *testing.T) {
	ci.Parallel(t)

	tmpDir := t.TempDir()

	tcases := []string{
		"foo..invalid",
		".invalid",
		"invalid.",
	}
	for _, tc := range tcases {
		configFile := filepath.Join(tmpDir, "conf1.hcl")
		err := os.WriteFile(configFile, []byte(`client{
			enabled = true
			meta = {
				"valid" = "yes"
				"`+tc+`" = "kaboom!"
				"nested.var" = "is nested"
				"deeply.nested.var" = "is deeply nested"
			}
    	}`), 0600)
		if err != nil {
			t.Fatalf("err: %s", err)
		}

		// Make a new command. We preemptively close the shutdownCh
		// so that the command exits immediately instead of blocking.
		ui := cli.NewMockUi()
		shutdownCh := make(chan struct{})
		close(shutdownCh)
		cmd := &Command{
			Version:    version.GetVersion(),
			Ui:         ui,
			ShutdownCh: shutdownCh,
		}

		// To prevent test failures on hosts whose hostname resolves to
		// a loopback address, we must append a bind address
		args := []string{"-client", "-data-dir=" + tmpDir, "-config=" + configFile, "-bind=169.254.0.1"}
		if code := cmd.Run(args); code != 1 {
			t.Fatalf("args: %v\nexit: %d\n", args, code)
		}

		expect := "Invalid Client.Meta key: " + tc
		out := ui.ErrorWriter.String()
		if !strings.Contains(out, expect) {
			t.Fatalf("expect to find %q\n\n%s", expect, out)
		}
	}
}

func TestCommand_InvalidCharInDatacenter(t *testing.T) {
	ci.Parallel(t)

	tmpDir := t.TempDir()

	tcases := []string{
		"char-\\000-in-the-middle",
		"ends-with-\\000",
		"\\000-at-the-beginning",
		"char-*-in-the-middle",
		"ends-with-*",
		"*-at-the-beginning",
	}
	for _, tc := range tcases {
		configFile := filepath.Join(tmpDir, "conf1.hcl")
		err := os.WriteFile(configFile, []byte(`
        datacenter = "`+tc+`"
        client{
			enabled = true
    	}`), 0600)
		if err != nil {
			t.Fatalf("err: %s", err)
		}

		// Make a new command. We preemptively close the shutdownCh
		// so that the command exits immediately instead of blocking.
		ui := cli.NewMockUi()
		shutdownCh := make(chan struct{})
		close(shutdownCh)
		cmd := &Command{
			Version:    version.GetVersion(),
			Ui:         ui,
			ShutdownCh: shutdownCh,
		}

		// To prevent test failures on hosts whose hostname resolves to
		// a loopback address, we must append a bind address
		args := []string{"-client", "-data-dir=" + tmpDir, "-config=" + configFile, "-bind=169.254.0.1"}
		if code := cmd.Run(args); code != 1 {
			t.Fatalf("args: %v\nexit: %d\n", args, code)
		}

		out := ui.ErrorWriter.String()
		exp := "Datacenter contains invalid characters (null or '*')"
		if !strings.Contains(out, exp) {
			t.Fatalf("expect to find %q\n\n%s", exp, out)
		}
	}
}

func TestCommand_NullCharInRegion(t *testing.T) {
	ci.Parallel(t)

	tmpDir := t.TempDir()

	tcases := []string{
		"char-\\000-in-the-middle",
		"ends-with-\\000",
		"\\000-at-the-beginning",
	}
	for _, tc := range tcases {
		configFile := filepath.Join(tmpDir, "conf1.hcl")
		err := os.WriteFile(configFile, []byte(`
        region = "`+tc+`"
        client{
			enabled = true
    	}`), 0600)
		if err != nil {
			t.Fatalf("err: %s", err)
		}

		// Make a new command. We preemptively close the shutdownCh
		// so that the command exits immediately instead of blocking.
		ui := cli.NewMockUi()
		shutdownCh := make(chan struct{})
		close(shutdownCh)
		cmd := &Command{
			Version:    version.GetVersion(),
			Ui:         ui,
			ShutdownCh: shutdownCh,
		}

		// To prevent test failures on hosts whose hostname resolves to
		// a loopback address, we must append a bind address
		args := []string{"-client", "-data-dir=" + tmpDir, "-config=" + configFile, "-bind=169.254.0.1"}
		if code := cmd.Run(args); code != 1 {
			t.Fatalf("args: %v\nexit: %d\n", args, code)
		}

		out := ui.ErrorWriter.String()
		exp := "Region contains invalid characters"
		if !strings.Contains(out, exp) {
			t.Fatalf("expect to find %q\n\n%s", exp, out)
		}
	}
}

// TestIsValidConfig asserts that invalid configurations return false.
func TestIsValidConfig(t *testing.T) {
	ci.Parallel(t)

	// The data dir must be absolute, and "/tmp" is not on Windows.
	dataDir := t.TempDir()

	cases := []struct {
		name string
		conf Config // merged into DefaultConfig()

		// err should appear in error output; success expected if err
		// is empty
		err string
	}{
		{
			name: "Default",
			conf: Config{
				DataDir: dataDir,
				Client:  &ClientConfig{Enabled: true},
			},
		},
		{
			name: "ParseLimitOff",
			conf: Config{
				DataDir: dataDir,
				Client:  &ClientConfig{Enabled: true},
				Limits:  config.Limits{ParseMaxTime: "0s"},
			},
			err: `limits: parse_max_time must be a duration above 0, not "0s"`,
		},
		{
			name: "NoMode",
			conf: Config{
				Client: &ClientConfig{Enabled: false},
				Server: &ServerConfig{Enabled: false},
			},
			err: "Must specify either",
		},
		{
			name: "RedundancyZoneUnsupported",
			conf: Config{
				Server: &ServerConfig{Enabled: true, RedundancyZone: "a"},
			},
			err: "server.redundancy_zone is not supported",
		},
		{
			name: "UpgradeVersionUnsupported",
			conf: Config{
				Server: &ServerConfig{Enabled: true, UpgradeVersion: "1.0.0"},
			},
			err: "server.upgrade_version is not supported",
		},
		{
			name: "LicensePathUnsupported",
			conf: Config{
				Server: &ServerConfig{Enabled: true, LicensePath: "/etc/norca.d/license.hclic"},
			},
			err: "server.license_path is not supported",
		},
		{
			name: "SentinelUnsupported",
			conf: Config{
				Client:   &ClientConfig{Enabled: true},
				Sentinel: &UnsupportedBlock{},
			},
			err: "sentinel is not supported",
		},
		{
			name: "AutopilotUnsupported",
			conf: Config{
				Server: &ServerConfig{Enabled: true},
				Autopilot: &config.AutopilotConfig{
					EnableRedundancyZones:   pointer.Of(true),
					DisableUpgradeMigration: pointer.Of(true),
					EnableCustomUpgrades:    pointer.Of(true),
				},
			},
			err: "autopilot.enable_redundancy_zones is not supported",
		},
		{
			name: "InvalidRegion",
			conf: Config{
				Client: &ClientConfig{
					Enabled: true,
				},
				Region: "Hello\000World",
			},
			err: "Region contains",
		},
		{
			name: "RegionWithSlash",
			conf: Config{
				Client: &ClientConfig{
					Enabled: true,
				},
				Region: "eu/west",
			},
			err: "Region contains invalid characters (null or '/')",
		},
		{
			name: "InvalidDatacenter",
			conf: Config{
				Client: &ClientConfig{
					Enabled: true,
				},
				Datacenter: "Hello\000World",
			},
			err: "Datacenter contains",
		},
		{
			name: "RelativeDir",
			conf: Config{
				Client: &ClientConfig{
					Enabled: true,
				},
				DataDir: "foo/bar",
			},
			err: "must be given as an absolute",
		},
		{
			name: "InvalidNodePoolChar",
			conf: Config{
				Client: &ClientConfig{
					Enabled:  true,
					NodePool: "not@valid",
				},
			},
			err: "Invalid node pool",
		},
		{
			name: "InvalidNodePoolName",
			conf: Config{
				Client: &ClientConfig{
					Enabled:  true,
					NodePool: structs.NodePoolAll,
				},
			},
			err: "not allowed",
		},
		{
			name: "NegativeMinDynamicPort",
			conf: Config{
				Client: &ClientConfig{
					Enabled:        true,
					MinDynamicPort: -1,
				},
			},
			err: "min_dynamic_port",
		},
		{
			name: "NegativeMaxDynamicPort",
			conf: Config{
				Client: &ClientConfig{
					Enabled:        true,
					MaxDynamicPort: -1,
				},
			},
			err: "max_dynamic_port",
		},
		{
			name: "BigMinDynamicPort",
			conf: Config{
				Client: &ClientConfig{
					Enabled:        true,
					MinDynamicPort: math.MaxInt32,
				},
			},
			err: "min_dynamic_port",
		},
		{
			name: "BigMaxDynamicPort",
			conf: Config{
				Client: &ClientConfig{
					Enabled:        true,
					MaxDynamicPort: math.MaxInt32,
				},
			},
			err: "max_dynamic_port",
		},
		{
			name: "MinMaxDynamicPortSwitched",
			conf: Config{
				Client: &ClientConfig{
					Enabled:        true,
					MinDynamicPort: 5000,
					MaxDynamicPort: 4000,
				},
			},
			err: "and max",
		},
		{
			name: "DynamicPortOk",
			conf: Config{
				DataDir: dataDir,
				Client: &ClientConfig{
					Enabled:        true,
					MinDynamicPort: 4000,
					MaxDynamicPort: 5000,
				},
			},
		},
		{
			name: "FirstInvalidMinDynamicPort",
			conf: Config{
				Client: &ClientConfig{
					Enabled:        true,
					MinDynamicPort: 65536,
				},
			},
			err: "Invalid dynamic port range: min_dynamic_port=65536\n",
		},
		{
			name: "FirstInvalidMaxDynamicPort",
			conf: Config{
				Client: &ClientConfig{
					Enabled:        true,
					MaxDynamicPort: 65536,
				},
			},
			err: "Invalid dynamic port range: max_dynamic_port=65536\n",
		},
		{
			name: "FirstInvalidMinAndMaxDynamicPort",
			conf: Config{
				Client: &ClientConfig{
					Enabled:        true,
					MinDynamicPort: 65536,
					MaxDynamicPort: 65536,
				},
			},
			err: "Invalid dynamic port range: min_dynamic_port=65536\n",
		},
		{
			name: "LastValidDynamicPort",
			conf: Config{
				DataDir: dataDir,
				Client: &ClientConfig{
					Enabled:        true,
					MinDynamicPort: 65535,
					MaxDynamicPort: 65535,
				},
			},
		},
		{
			name: "BadReservedPorts",
			conf: Config{
				Client: &ClientConfig{
					Enabled: true,
					Reserved: &Resources{
						ReservedPorts: "3-2147483647",
					},
				},
			},
			err: `reserved.reserved_ports "3-2147483647" invalid: port must be < 65536 but found 2147483647`,
		},
		{
			name: "NegativeReservedCPU",
			conf: Config{
				DataDir: dataDir,
				Client:  &ClientConfig{Enabled: true, Reserved: &Resources{CPU: -1}},
			},
			err: "reserved.cpu must not be negative, but is -1",
		},
		{
			name: "NegativeReservedMemory",
			conf: Config{
				DataDir: dataDir,
				Client:  &ClientConfig{Enabled: true, Reserved: &Resources{MemoryMB: -1}},
			},
			err: "reserved.memory must not be negative, but is -1",
		},
		{
			name: "NegativeReservedDisk",
			conf: Config{
				DataDir: dataDir,
				Client:  &ClientConfig{Enabled: true, Reserved: &Resources{DiskMB: -1}},
			},
			err: "reserved.disk must not be negative, but is -1",
		},
		{
			name: "BadHostNetworkReservedPorts",
			conf: Config{
				Client: &ClientConfig{
					Enabled: true,
					HostNetworks: []*structs.ClientHostNetworkConfig{
						&structs.ClientHostNetworkConfig{
							Name:          "test",
							ReservedPorts: "3-2147483647",
						},
					},
				},
			},
			err: `host_network["test"].reserved_ports "3-2147483647" invalid: port must be < 65536 but found 2147483647`,
		},
		{
			name: "FirstInvalidReservedPort",
			conf: Config{
				Client: &ClientConfig{
					Enabled: true,
					Reserved: &Resources{
						ReservedPorts: "22,65536",
					},
				},
			},
			err: `reserved.reserved_ports "22,65536" invalid: port must be < 65536 but found 65536`,
		},
		{
			name: "FirstInvalidHostNetworkReservedPort",
			conf: Config{
				Client: &ClientConfig{
					Enabled: true,
					HostNetworks: []*structs.ClientHostNetworkConfig{
						{
							Name:          "test",
							ReservedPorts: "60000-65536",
						},
					},
				},
			},
			err: `host_network["test"].reserved_ports "60000-65536" invalid: port must be < 65536 but found 65536`,
		},
		{
			name: "BadArtifact",
			conf: Config{
				Client: &ClientConfig{
					Enabled: true,
					Artifact: &config.ArtifactConfig{
						HTTPReadTimeout: pointer.Of("-10m"),
					},
				},
			},
			err: "client.artifact block invalid: http_read_timeout must be > 0",
		},
		{
			name: "BadHostVolumeConfig",
			conf: Config{
				DataDir: dataDir,
				Client: &ClientConfig{
					Enabled: true,
					HostVolumes: []*structs.ClientHostVolumeConfig{
						{
							Name:     "test",
							ReadOnly: true,
						},
						{
							Name:     "test",
							ReadOnly: true,
							Path:     "/random/path",
						},
					},
				},
			},
			err: "Missing path in host_volume config",
		},
		{
			name: "ValidHostVolumeConfig",
			conf: Config{
				DataDir: dataDir,
				Client: &ClientConfig{
					Enabled: true,
					HostVolumes: []*structs.ClientHostVolumeConfig{
						{
							Name:     "test",
							ReadOnly: true,
							Path:     "/random/path1",
						},
						{
							Name:     "test",
							ReadOnly: true,
							Path:     "/random/path2",
						},
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mui := cli.NewMockUi()
			cmd := &Command{Ui: mui}
			config := DefaultConfig().Merge(&tc.conf)
			result := cmd.IsValidConfig(config, DefaultConfig())
			if tc.err == "" {
				// No error expected
				assert.True(t, result, mui.ErrorWriter.String())
				return
			}

			// Error expected
			assert.False(t, result)
			require.Contains(t, mui.ErrorWriter.String(), tc.err)
			t.Logf("%s returned: %s", tc.name, mui.ErrorWriter.String())
		})
	}
}

// Every metric of the agent is named norca.<family>.*. Not parallel:
// setupTelemetry replaces the go-metrics global.
func TestCommand_SetupTelemetry_ServiceName(t *testing.T) {
	cmd := &Command{Ui: cli.NewMockUi()}
	inm, err := cmd.setupTelemetry(DefaultConfig(), nil)
	require.NoError(t, err)

	metrics.IncrCounter([]string{"server", "rpc", "request"}, 1)
	var found bool
	for _, interval := range inm.Data() {
		interval.RLock()
		for key := range interval.Counters {
			found = found || strings.HasPrefix(key, "norca.server.rpc.request")
		}
		interval.RUnlock()
	}
	require.True(t, found, "no norca.server.rpc.request in the in-memory sink")
}

// A graceful leave waits gracefulTimeout, plus the time of the drain when the
// client drains its node on shutdown; without a deadline it has no limit.
func TestLeaveTimeout(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name        string
		client      *clientconfig.Config
		wantTimeout time.Duration
		wantLimited bool
	}{
		{
			name:        "no client",
			wantTimeout: gracefulTimeout,
			wantLimited: true,
		},
		{
			name:        "client without drain_on_shutdown",
			client:      &clientconfig.Config{MaxKillTimeout: 30 * time.Second},
			wantTimeout: gracefulTimeout,
			wantLimited: true,
		},
		{
			name: "dev mode does not drain",
			client: &clientconfig.Config{
				DevMode:        true,
				MaxKillTimeout: 30 * time.Second,
				Drain:          &clientconfig.DrainConfig{Deadline: 2 * time.Minute},
			},
			wantTimeout: gracefulTimeout,
			wantLimited: true,
		},
		{
			name: "deadline",
			client: &clientconfig.Config{
				MaxKillTimeout: 30 * time.Second,
				Drain:          &clientconfig.DrainConfig{Deadline: 2 * time.Minute},
			},
			wantTimeout: 2*time.Minute + clientconfig.SelfDrainMargin + gracefulTimeout,
			wantLimited: true,
		},
		{
			name: "force",
			client: &clientconfig.Config{
				MaxKillTimeout: 20 * time.Second,
				Drain:          &clientconfig.DrainConfig{Deadline: time.Hour, Force: true},
			},
			wantTimeout: 20*time.Second + clientconfig.SelfDrainMargin + gracefulTimeout,
			wantLimited: true,
		},
		{
			name: "no deadline",
			client: &clientconfig.Config{
				MaxKillTimeout: 30 * time.Second,
				Drain:          &clientconfig.DrainConfig{Deadline: 0},
			},
			wantLimited: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			timeout, limited := leaveTimeout(tc.client)
			must.Eq(t, tc.wantLimited, limited)
			must.Eq(t, tc.wantTimeout, timeout)
		})
	}
}

// The wait for a graceful leave ends with the leave, with another signal or
// at the timeout; a wait without a limit ends only with the first two.
func TestWaitForLeave(t *testing.T) {
	ci.Parallel(t)

	// wait runs waitForLeave and reports its exit code and when it returned.
	wait := func(signalCh chan os.Signal, left chan struct{}, timeout time.Duration, limited bool) (chan int, *time.Time) {
		done := make(chan int, 1)
		var at time.Time
		go func() {
			code := waitForLeave(signalCh, left, timeout, limited)
			at = time.Now()
			done <- code
		}()
		return done, &at
	}

	t.Run("the leave ends before the timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			left := make(chan struct{})
			done, at := wait(make(chan os.Signal, 1), left, 2*time.Minute, true)

			// The drain lasts far longer than gracefulTimeout.
			time.Sleep(time.Minute)
			synctest.Wait()
			must.Eq(t, 0, len(done), must.Sprint("the wait ended before the leave"))
			close(left)
			must.Eq(t, 0, <-done)
			must.Eq(t, time.Minute, at.Sub(start))
		})
	})

	t.Run("the timeout ends the wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			done, at := wait(make(chan os.Signal, 1), make(chan struct{}), 2*time.Minute, true)
			must.Eq(t, 1, <-done)
			must.Eq(t, 2*time.Minute, at.Sub(start))
		})
	})

	t.Run("a second signal ends the wait at once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			signalCh := make(chan os.Signal, 1)
			done, at := wait(signalCh, make(chan struct{}), 2*time.Minute, true)
			time.Sleep(10 * time.Second)
			signalCh <- os.Interrupt
			must.Eq(t, 1, <-done)
			must.Eq(t, 10*time.Second, at.Sub(start))
		})
	})

	t.Run("a SIGPIPE or a SIGHUP does not end the wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			signalCh := make(chan os.Signal, 1)
			left := make(chan struct{})
			done, at := wait(signalCh, left, 2*time.Minute, true)
			time.Sleep(time.Second)
			signalCh <- syscall.SIGPIPE
			time.Sleep(time.Second)
			signalCh <- syscall.SIGHUP
			time.Sleep(time.Second)
			synctest.Wait()
			must.Eq(t, 0, len(done), must.Sprint("a SIGPIPE or a SIGHUP ended the wait"))
			close(left)
			must.Eq(t, 0, <-done)
			must.Eq(t, 3*time.Second, at.Sub(start))
		})
	})

	t.Run("no limit waits for the leave", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			left := make(chan struct{})
			done, _ := wait(make(chan os.Signal, 1), left, 0, false)
			time.Sleep(24 * time.Hour)
			synctest.Wait()
			must.Eq(t, 0, len(done), must.Sprint("a wait without a limit ended on its own"))
			close(left)
			must.Eq(t, 0, <-done)
		})
	})

	t.Run("no limit still ends with a second signal", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			signalCh := make(chan os.Signal, 1)
			done, _ := wait(signalCh, make(chan struct{}), 0, false)
			signalCh <- syscall.SIGTERM
			must.Eq(t, 1, <-done)
		})
	})
}
