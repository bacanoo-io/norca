// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"golang.org/x/sys/unix"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	ctestutil "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/catalog"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/loader"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// A client that can be killed runs in a process of its own: this test program, which runs only
// TestClientProcess, with the path of a clientProcess in this variable.
const clientProcessEnv = "NORCA_TEST_CLIENT_PROCESS"

// clientProcess is what the test tells the process of a client.
type clientProcess struct {
	Dir    string // with the state and the allocations
	Driver string
	Alloc  *structs.Allocation

	// Until is the moment at which the client writes a file with this name:
	// "started": StartTask has started the process of the task, and does not return
	// "stopping": StopLeftover waits for the end of the process that was left
	// "running": the client knows that the task runs. The file has the state of the task
	Until string
}

func (c *clientProcess) say(text string) {
	path := filepath.Join(c.Dir, c.Until)
	if err := os.WriteFile(path+".new", []byte(text), 0o644); err == nil {
		_ = os.Rename(path+".new", path)
	}
}

// interruptedLoader gives a driver with interruptions.
type interruptedLoader struct {
	loader.PluginCatalog
	c *clientProcess
}

func (l interruptedLoader) Dispense(name, pluginType string, cfg *base.AgentConfig, logger hclog.Logger) (loader.PluginInstance, error) {
	instance, err := l.PluginCatalog.Dispense(name, pluginType, cfg, logger)
	if err != nil || name != l.c.Driver {
		return instance, err
	}
	return interruptedInstance{instance, &interruptedDriver{instance.Plugin().(drivers.DriverPlugin), l.c}}, nil
}

type interruptedInstance struct {
	loader.PluginInstance
	driver *interruptedDriver
}

func (i interruptedInstance) Plugin() any { return i.driver }

type interruptedDriver struct {
	drivers.DriverPlugin
	c *clientProcess
}

func (d *interruptedDriver) StartTask(cfg *drivers.TaskConfig) (*drivers.TaskHandle, *drivers.DriverNetwork, error) {
	handle, network, err := d.DriverPlugin.StartTask(cfg)
	if d.c.Until == "started" {
		d.c.say(fmt.Sprintf("error: %v", err))
		select {}
	}
	return handle, network, err
}

func (d *interruptedDriver) StopLeftover(ctx context.Context, start *drivers.TaskStart, timeout time.Duration, signal string) (bool, error) {
	if d.c.Until == "stopping" {
		// The task ignores the signal, so it is still there then
		time.AfterFunc(time.Second, func() { d.c.say("waiting") })
	}
	return d.DriverPlugin.(drivers.LeftoverStopper).StopLeftover(ctx, start, timeout, signal)
}

// TestClientProcess is the process of a client, and no test of its own.
func TestClientProcess(t *testing.T) {
	path := os.Getenv(clientProcessEnv)
	if path == "" {
		t.Skip("the process of a client for other tests")
	}
	text, err := os.ReadFile(path)
	must.NoError(t, err)
	c := new(clientProcess)
	must.NoError(t, json.Unmarshal(text, c))
	client, cleanup := TestClient(t, func(conf *config.Config) {
		conf.DevMode = false
		conf.StateDir, conf.AllocDir = filepath.Join(c.Dir, "state"), filepath.Join(c.Dir, "allocs")
		conf.Options["driver.raw_exec.enable"] = "1"
		conf.ChrootEnv = ci.TinyChroot
		conf.PluginLoader = interruptedLoader{catalog.TestPluginLoaderWithOptions(t, "", conf.Options, nil), c}
	})
	if c.Until == "started" {
		c.Alloc.NodeID = client.NodeID()
		must.NoError(t, client.addAlloc(c.Alloc, "", nil))
	}
	if c.Until != "running" {
		time.Sleep(time.Minute) // it is killed
		return
	}

	ar, err := client.getAllocRunner(c.Alloc.ID)
	must.NoError(t, err)
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		return ar.AllocState().ClientStatus == structs.AllocClientStatusRunning
	}), wait.Timeout(40*time.Second), wait.Gap(20*time.Millisecond)))
	text, err = json.Marshal(ar.AllocState().TaskStates[c.Alloc.Job.TaskGroups[0].Tasks[0].Name])
	must.NoError(t, err)
	c.say(string(text))

	// The end of the input is the end of the test
	_, _ = io.Copy(io.Discard, os.Stdin)
	ar.Destroy()
	<-ar.DestroyCh()
	must.NoError(t, cleanup())
}

// run starts the process and returns what it says at its moment. The process ends by itself
// when end is called, or is killed.
func (c *clientProcess) run(t *testing.T, program string) (said string, end func(kill bool)) {
	t.Helper()
	path := filepath.Join(c.Dir, c.Until+".json")
	text, err := json.Marshal(c)
	must.NoError(t, err)
	must.NoError(t, os.WriteFile(path, text, 0o600))

	cmd := exec.Command(program, "-test.run", "^TestClientProcess$", "-test.v")
	cmd.Env = append(os.Environ(), clientProcessEnv+"="+path)
	output, err := os.Create(filepath.Join(c.Dir, c.Until+".log"))
	must.NoError(t, err)
	cmd.Stdout, cmd.Stderr = output, output
	input, err := cmd.StdinPipe()
	must.NoError(t, err)
	must.NoError(t, cmd.Start())
	ended := false
	end = func(kill bool) {
		if ended {
			return
		}
		ended = true
		orphans := descendants(t, cmd.Process.Pid)
		if kill {
			_ = cmd.Process.Kill()
		}
		_ = input.Close()
		_ = cmd.Wait()
		_ = output.Close()
		for _, pid := range orphans {
			go func() { _, _ = unix.Wait4(pid, nil, 0, nil) }()
		}
	}
	t.Cleanup(func() { end(true) })

	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		text, err := os.ReadFile(filepath.Join(c.Dir, c.Until))
		said = string(text)
		return err == nil
	}), wait.Timeout(50*time.Second), wait.Gap(20*time.Millisecond)), must.Func(func() string {
		log, _ := os.ReadFile(output.Name())
		return string(log[max(0, len(log)-6000):])
	}))
	return said, end
}

// descendants returns the processes that the one with the ID has started, and those that these
// have started.
func descendants(t *testing.T, pid int) []int {
	t.Helper()
	files, err := filepath.Glob("/proc/[0-9]*/stat")
	must.NoError(t, err)
	var pids []int
	for _, file := range files {
		stat, _ := os.ReadFile(file) // empty when the process has ended
		_, rest, _ := strings.Cut(string(stat), ") ")
		if fields := strings.Fields(rest); len(fields) > 1 && fields[1] == strconv.Itoa(pid) {
			child, err := strconv.Atoi(filepath.Base(filepath.Dir(file)))
			must.NoError(t, err)
			pids = append(append(pids, child), descendants(t, child)...)
		}
	}
	return pids
}

// interruptedTask returns an allocation with a task of two processes, and the text in their
// command lines that finds them.
func interruptedTask(driver string, ignoresSignal bool) (*structs.Allocation, string) {
	alloc := mock.Alloc()
	tg := alloc.Job.TaskGroups[0]
	tg.Services, tg.Networks = nil, nil
	task := tg.Tasks[0]
	trap, mark := "", fmt.Sprintf("sleep 1000.%d", time.Now().UnixNano())
	if ignoresSignal {
		trap = "trap '' INT; "
	}
	task.Driver, task.Services = driver, nil
	task.Config = map[string]any{"command": "/bin/sh", "args": []string{"-c",
		trap + mark + " & while true; do sleep 0.1; done"}}
	task.KillTimeout = 3 * time.Second
	return alloc, mark
}

// processesWith returns the processes that run with all the texts in their command line.
func processesWith(t *testing.T, texts ...string) []int {
	t.Helper()
	files, err := filepath.Glob("/proc/[0-9]*/cmdline")
	must.NoError(t, err)
	var pids []int
	for _, file := range files {
		line, _ := os.ReadFile(file) // empty when the process has ended
		command := strings.ReplaceAll(string(line), "\x00", " ")
		if slices.ContainsFunc(texts, func(text string) bool { return !strings.Contains(command, text) }) {
			continue
		}
		pid, err := strconv.Atoi(filepath.Base(filepath.Dir(file)))
		must.NoError(t, err)
		pids = append(pids, pid)
	}
	return pids
}

// The client is killed after the driver has started the process of a task and before it has the
// handle. The next client stops this process and runs the task once.
func TestClient_KilledWhileStarting(t *testing.T) {
	ci.Parallel(t)
	ctestutil.RequireRoot(t)

	// The processes that a killed client leaves become children of this one, which waits for
	// them. An init does this on a real machine, but often there is none in a container.
	must.NoError(t, unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0))
	t.Cleanup(func() { _ = unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 0, 0, 0, 0) })

	// A program with a name that ends in .test looks for the one of Norca on the PATH, and the
	// container of an exec task has none.
	program := filepath.Join(t.TempDir(), "client")
	text, err := os.ReadFile(os.Args[0])
	must.NoError(t, err)
	must.NoError(t, os.WriteFile(program, text, 0o755))

	for _, driver := range []string{"raw_exec", "exec"} {
		for _, twice := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s twice=%v", driver, twice), func(t *testing.T) {
				if driver == "exec" {
					ctestutil.RequireCgroupsWritable(t)
				}
				dir := t.TempDir()
				must.NoError(t, os.Chmod(filepath.Dir(dir), 0o755)) // the user of the task has to get in
				for _, sub := range []string{"state", "allocs"} {
					must.NoError(t, os.Mkdir(filepath.Join(dir, sub), 0o755))
				}
				alloc, mark := interruptedTask(driver, twice)
				t.Cleanup(func() {
					for _, pid := range processesWith(t, mark) {
						_ = syscall.Kill(pid, syscall.SIGKILL)
					}
				})
				starts := func() []int { return processesWith(t, mark, "while true") }

				said, end := (&clientProcess{Dir: dir, Driver: driver, Alloc: alloc, Until: "started"}).run(t, program)
				must.Eq(t, "error: <nil>", said)
				must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return len(processesWith(t, mark)) == 2 }),
					wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
				end(true)
				left := processesWith(t, mark)
				must.Len(t, 2, left)

				if twice {
					_, end = (&clientProcess{Dir: dir, Driver: driver, Alloc: alloc, Until: "stopping"}).run(t, program)
					end(true)
					must.Eq(t, left, processesWith(t, mark))
				}

				said, end = (&clientProcess{Dir: dir, Driver: driver, Alloc: alloc, Until: "running"}).run(t, program)
				must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return len(processesWith(t, mark)) >= 2 }),
					wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
				now := processesWith(t, mark)
				for _, pid := range left {
					must.SliceNotContains(t, now, pid, must.Sprint("the interrupted start still runs"))
				}
				must.Len(t, 1, starts(), must.Sprint("the task runs more than once"))

				var task structs.TaskState
				must.NoError(t, json.Unmarshal([]byte(said), &task))
				must.True(t, slices.ContainsFunc(task.Events, func(event *structs.TaskEvent) bool {
					return event.Type == structs.TaskStartInterrupted && strings.Contains(event.DisplayMessage, "is stopped")
				}))
				must.Zero(t, task.Restarts)

				end(false)
				must.SliceEmpty(t, processesWith(t, mark))
			})
		}
	}
}
