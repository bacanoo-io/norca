// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"testing"

	plugin "github.com/hashicorp/go-plugin"
)

// fakeProcessTable stands in for the operating system: the start stamp of
// each PID that runs; a PID that is not in it does not run.
type fakeProcessTable map[int]uint64

func (f fakeProcessTable) start(pid int) (uint64, error) {
	if s, ok := f[pid]; ok {
		return s, nil
	}
	return 0, os.ErrNotExist
}

func useProcessTable(t *testing.T, table fakeProcessTable) {
	t.Helper()
	saved := pluginProcessStart
	pluginProcessStart = table.start
	t.Cleanup(func() { pluginProcessStart = saved })
}

func TestCheckPluginProcess(t *testing.T) {
	useProcessTable(t, fakeProcessTable{
		4100: 900,  // the plugin that wrote the config, still running
		4200: 1700, // a process that took the PID of a plugin started at 650
	})

	cases := []struct {
		name     string
		pid      int
		recorded uint64
		refused  bool
	}{
		{name: "same process", pid: 4100, recorded: 900},
		{name: "pid taken by a later process", pid: 4200, recorded: 650, refused: true},
		{name: "no process with the pid", pid: 4300, recorded: 1200, refused: true},
		{name: "config without a stamp", pid: 4200, recorded: 0},
		{name: "config without a pid", pid: 0, recorded: 650},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkPluginProcess(tc.pid, tc.recorded)
			if got := errors.Is(err, ErrPluginProcessChanged); got != tc.refused {
				t.Fatalf("checkPluginProcess(%d, %d) = %v, refused want %v", tc.pid, tc.recorded, err, tc.refused)
			}
			if !tc.refused && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestReattachConfig_PidStartRoundTrip(t *testing.T) {
	addr, _ := net.ResolveTCPAddr("tcp", "127.0.0.1:14123")
	useProcessTable(t, fakeProcessTable{4100: 900})

	rc := ReattachConfigFromGoPlugin(&plugin.ReattachConfig{
		Protocol: plugin.ProtocolGRPC,
		Addr:     addr,
		Pid:      4100,
	})
	if rc.PidStart != 900 {
		t.Fatalf("PidStart = %d, want the stamp of the plugin process 900", rc.PidStart)
	}
	if _, err := ReattachConfigToGoPlugin(rc); err != nil {
		t.Fatalf("the config of a running plugin is refused: %v", err)
	}

	// the plugin exits; a new process gets its PID
	useProcessTable(t, fakeProcessTable{4100: 2400})
	if _, err := ReattachConfigToGoPlugin(rc); !errors.Is(err, ErrPluginProcessChanged) {
		t.Fatalf("the config of a PID taken by another process: err = %v, want ErrPluginProcessChanged", err)
	}
}

// TestProcessStartStamp reads the stamps of real processes: a process keeps
// its stamp, and a process that exited has none.
func TestProcessStartStamp(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("the stamp of this system is read by gopsutil")
	}

	self, err := processStartStamp(os.Getpid())
	if err != nil || self == 0 {
		t.Fatalf("stamp of the test process: %d, %v", self, err)
	}
	again, _ := processStartStamp(os.Getpid())
	if again != self {
		t.Fatalf("the stamp of the test process changed: %d, then %d", self, again)
	}

	// the child runs until its stdin is closed
	child := exec.Command(os.Args[0], "-test.run=^TestProcessStartStampChild$")
	child.Env = append(os.Environ(), stampChildEnv+"=1")
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	started, err := processStartStamp(pid)
	if err != nil {
		t.Fatalf("stamp of a running child: %v", err)
	}
	_ = stdin.Close()
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	if after, err := processStartStamp(pid); err == nil && after == started {
		t.Fatalf("an exited child still has its stamp %d", after)
	}
}

const stampChildEnv = "NORCA_TEST_STAMP_CHILD"

// TestProcessStartStampChild is the child process of TestProcessStartStamp.
func TestProcessStartStampChild(t *testing.T) {
	if os.Getenv(stampChildEnv) == "" {
		t.Skip("runs as the child of TestProcessStartStamp")
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}
