// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package shim

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/client/lib/fifo"
	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/resources"
	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/resources/process"
	"github.com/bacanoo-io/norca/norca/drivers/shared/leftover"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/hashicorp/go-set/v2"
	"github.com/opencontainers/cgroups"
	_ "github.com/opencontainers/cgroups/devices" // sets cgroups.DevicesSetV2
	devconfig "github.com/opencontainers/cgroups/devices/config"
	"github.com/opencontainers/runc/libcontainer/specconv"
	"golang.org/x/sys/unix"
)

// Options represent Task configuration options.
type Options struct {
	Command        string
	Arguments      []string
	UnveilPaths    []string
	UnveilDefaults bool
	OOMScoreAdj    int
	PidsLimit      int64 // pids.max; 0 means no limit
}

// Environment represents runtime configuration.
type Environment struct {
	User         string            // user the command will run as (may be empty / synthetic)
	OutPipe      string            // io pipe path for stdout
	ErrPipe      string            // io pipe path for stderr
	Env          map[string]string // environment variables of the command, not of what starts it
	TaskDir      string            // task directory
	StatusFile   string            // file that the shim leaves the exit status of the command in
	Cgroup       string            // task cgroup path
	Net          string            // allocation network namespace path
	Memory       uint64            // memory in megabytes
	MemoryMax    uint64            // memory_max in megabytes
	CPUBandwidth uint64            // cpu / cores bandwidth
	OOMScoreAdj  int               // oom_score_adj for the task
	PidsLimit    int64             // pids.max; 0 means no limit
	AllowSwap    bool              // leave memory.swap.max unset (swap allowed)
}

type ExecTwo interface {
	// Start the Task process.
	Start() error

	// Process returns the process associated with exec.
	//
	// Must only be called after Start.
	Process() leftover.Process

	// WaitCh gets the result when the process has ended, once.
	//
	// Must only be called after Start.
	WaitCh() process.WaitCh

	// Stats returns current resource utilization.
	//
	// Must only be called after Start.
	Stats() *resources.Utilization

	// Signal [kill()] the process.
	//
	// Must be called after Start.
	Signal(syscall.Signal) error

	// Stop the process.
	//
	// Must be called after Start.
	Stop(syscall.Signal, time.Duration) error

	// Kill all processes of the task at once.
	//
	// Must be called after Start.
	Kill() error
}

// New an ExecTwo, an instantiation of the exec2 driver.
func New(env *Environment, opts *Options) ExecTwo {
	return &exe{
		env:  env,
		opts: opts,
		cpu:  new(resources.TrackCPU),
	}
}

// Recover an ExecTwo, an already running instance of the exec2 driver. The
// error is process.ErrGone when the process has ended and has left no exit
// status.
func Recover(p leftover.Process, env *Environment) (ExecTwo, error) {
	waiter, err := process.WaitPID(p, env.StatusFile)
	if err != nil {
		return nil, err
	}
	return &exe{
		process: p,
		env:     env,
		opts:    nil, // already started, not used now
		waiter:  waiter,
		signals: process.Signals(p),
		cpu:     new(resources.TrackCPU),
	}, nil
}

type exe struct {
	// comes from task config
	env  *Environment
	opts *Options

	// comes from runtime
	process leftover.Process
	cpu     *resources.TrackCPU
	waiter  process.WaitCh
	signals process.Signaler
}

func (e *exe) Start() error {
	uid, gid, home, err := dynamic.LookupUser(e.env.User)
	if err != nil {
		return fmt.Errorf("failed to lookup user: %w", err)
	}

	// find out cgroup file descriptor
	fd, cleanup, err := e.openCG()
	if err != nil {
		return fmt.Errorf("failed to open cgroup for descriptor: %w", err)
	}

	// close the cgroup descriptor after start or failure
	defer cleanup()

	// set resource constraints
	if err = e.constrain(); err != nil {
		return fmt.Errorf("failed to write cgroup constraints: %w", err)
	}

	// root may open each device of the host by its file mode
	if uid == 0 {
		if err = limitDevices(e.env.Cgroup); err != nil {
			return fmt.Errorf("failed to set the devices of the cgroup: %w", err)
		}
	}

	// set permissions on fifos for logging output
	if err = e.fixPipes(uid, gid); err != nil {
		return fmt.Errorf("failed to set logging pipe ownership: %w", err)
	}

	// create sandbox using nsenter, unshare, and our cgroup
	vars, err := environmentFile(e.environ(home))
	if err != nil {
		return fmt.Errorf("failed to hand over the environment: %w", err)
	}
	defer func() { _ = vars.Close() }()
	status, err := process.CreateStatus(e.env.StatusFile)
	if err != nil {
		return fmt.Errorf("failed to make the file for the exit status: %w", err)
	}
	defer func() { _ = status.Close() }()
	cmd, err := e.prepare(vars, status, fd, uid, gid)
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return fmt.Errorf("failed to start command: %w", err)
	}
	started := false
	defer func() {
		// nobody knows the process of a start that has failed
		if !started {
			_ = e.writeCG("cgroup.kill", "1")
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	// set oom_score_adj
	if e.env.OOMScoreAdj > 0 {
		if err = e.setOomScoreAdj(cmd.Process.Pid); err != nil {
			return fmt.Errorf("failed to set oom score adj: %w", err)
		}
	}

	// attach to the underlying unix process
	if e.process, err = leftover.Identify(cmd.Process.Pid); err != nil {
		return fmt.Errorf("failed to read the start of the process: %w", err)
	}
	e.signals = process.Signals(e.process)
	e.waiter = process.WaitProc(cmd.Process)
	started = true

	return nil
}

// limitDevices lets the processes of a cgroup open only the devices that each container has, as
// /dev/null, and no disk.
func limitDevices(cgroup string) error {
	var rules []*devconfig.Rule
	for _, device := range specconv.AllowedDevices {
		rules = append(rules, &device.Rule)
	}
	return cgroups.DevicesSetV2(cgroup, &cgroups.Resources{Devices: rules})
}

func (e *exe) fixPipes(uid, gid int) error {
	if err := fifo.Chown(e.env.OutPipe, uid, gid); err != nil {
		return err
	}
	if err := fifo.Chown(e.env.ErrPipe, uid, gid); err != nil {
		return err
	}
	return nil
}

func (e *exe) Process() leftover.Process {
	return e.process
}

func (e *exe) WaitCh() process.WaitCh {
	return e.waiter
}

func (e *exe) Signal(s syscall.Signal) error {
	return e.signals.Send(s)
}

func (e *exe) Stop(signal syscall.Signal, timeout time.Duration) error {
	// politely ask the group to terminate via user specified signal
	err := e.Signal(signal)
	if errors.Is(err, os.ErrProcessDone) {
		err = nil
	}
	if e.blockPIDs(timeout) {
		// no more mr. nice guy, kill the whole cgroup
		return errors.Join(err, e.Kill())
	}
	return err
}

func (e *exe) Kill() error {
	err := e.writeCG("cgroup.kill", "1")
	if err == nil {
		return nil
	}
	// without its first process the rest of the PID namespace ends too
	if killErr := e.signals.Send(syscall.SIGKILL); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
		return errors.Join(err, killErr)
	}
	return nil
}

func (e *exe) Stats() *resources.Utilization {
	memCurrentS, _ := e.readCG("memory.current")
	memCurrent, _ := strconv.Atoi(memCurrentS)

	swapCurrentS, _ := e.readCG("memory.swap.current")
	swapCurrent, _ := strconv.Atoi(swapCurrentS)

	memStatS, _ := e.readCG("memory.stat")
	memCache := extractRe(memStatS)

	cpuStatsS, _ := e.readCG("cpu.stat")
	usr, system, total := extractCPU(cpuStatsS)
	userPct, systemPct, totalPct := e.cpu.Percent(usr, system, total)

	specs := resources.GetSpecs()
	ticks := (.01 * totalPct) * resources.Percent(int(specs.Ticks())/specs.Cores)

	return &resources.Utilization{
		// memory stats
		Memory: uint64(memCurrent),
		Swap:   uint64(swapCurrent),
		Cache:  memCache,

		// cpu stats
		System:  systemPct,
		User:    userPct,
		Percent: totalPct,
		Ticks:   ticks,
	}
}

func (e *exe) openCG() (int, func(), error) {
	fd, err := unix.Open(e.env.Cgroup, unix.O_PATH, 0)
	cleanup := func() { _ = unix.Close(fd) }
	return fd, cleanup, err
}

func (e *exe) readCG(file string) (string, error) {
	file = filepath.Join(e.env.Cgroup, file)
	b, err := os.ReadFile(file)
	return strings.TrimSpace(string(b)), err
}

func (e *exe) writeCG(file, content string) error {
	file = filepath.Join(e.env.Cgroup, file)
	f, err := os.OpenFile(file, os.O_WRONLY, 0o700)
	if err != nil {
		return fmt.Errorf("failed to open cgroup file: %w", err)
	}
	if _, err = f.WriteString(content); err != nil {
		_ = f.Close()
		return fmt.Errorf("failed to write cgroup file: %w", err)
	}

	return f.Close()
}

// environ returns the environment variables of the command of the task.
func (e *exe) environ(home string) []string {
	env := make(map[string]string, len(e.env.Env)+3)
	maps.Copy(env, e.env.Env)

	// override and remove some variables
	ignoredEnv := set.From([]string{
		// remove useless envs
		"LS_COLORS",
		"XAUTHORITY",
		"DISPLAY",
		"COLORTERM",
		"MAIL",
	})

	env["USER"] = e.env.User
	env["HOME"] = home

	// set the tmp directory to the one made for the task
	env["TMPDIR"] = filepath.Join(e.env.TaskDir, allocdir.TmpDirName)

	// copy environment variables into list form
	result := make([]string, 0, len(env))
	for k, v := range env {
		if ignoredEnv.Contains(k) || strings.HasPrefix(k, "LD_") {
			continue // skip setting ignored or dynamic linker variables
		}
		result = append(result, k+"="+v)
	}

	return result
}

// helperEnv is the whole environment of the programs that build the sandbox. They begin as
// root, so nothing of the environment of the task may reach them.
var helperEnv = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}

// environmentFile returns a file in memory with the environment variables of the command. The
// shim gets it open (environmentFD), so that they are neither in the environment nor in the
// arguments of the programs before it.
func environmentFile(vars []string) (*os.File, error) {
	fd, err := unix.MemfdCreate("environment", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "environment")
	if err := json.NewEncoder(f).Encode(vars); err != nil {
		_ = f.Close()
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func self() string {
	executable, err := os.Executable()
	if err != nil {
		msg := fmt.Sprintf("plugin: unable to find executable: %v", err)
		panic(msg)
	}

	// when running unit tests we must fix the grandparent of the output
	// executable to allow execution as other users
	if strings.HasSuffix(executable, ".test") {
		parent := filepath.Dir(executable)
		gparent := filepath.Dir(parent)
		if err = os.Chmod(gparent, 0755); err != nil {
			msg := fmt.Sprintf("plugin: unable to chmod: %v", err)
			panic(msg)
		}
	}

	return executable
}

// parameters returns the command line that starts the task. The programs in it are found in the
// PATH of the agent, and named by their full path also where one of them runs the next.
func (e *exe) parameters(uid, gid int) ([]string, error) {
	var result []string

	unshare, err := exec.LookPath("unshare")
	if err != nil {
		return nil, fmt.Errorf("failed to find unshare: %w", err)
	}

	// setup nsenter if task was assigned a network namespace
	if net := e.env.Net; net != "" {
		nsenter, err := exec.LookPath("nsenter")
		if err != nil {
			return nil, fmt.Errorf("failed to find nsenter: %w", err)
		}
		result = append(
			result,
			nsenter,
			"--no-fork",
			fmt.Sprintf("--net=%s", net),
			"--",
		)
	}

	// setup unshare for ipc, pid namespaces
	result = append(result,
		unshare,
		"--ipc",
		"--pid",
		"--mount-proc",
		"--fork",
		"--kill-child=SIGKILL",
		fmt.Sprintf("--setuid=%d", uid),
		fmt.Sprintf("--setgid=%d", gid),
		"--",
	)

	// setup ourself '$0 exec2-shim' for unveil
	result = append(result, self(), SubCommand)
	result = append(result, strconv.FormatBool(e.opts.UnveilDefaults))
	result = append(result, e.env.OutPipe)
	result = append(result, e.env.ErrPipe)
	result = append(result, e.opts.UnveilPaths...)
	result = append(result, "--")

	// append the user command
	result = append(result, e.opts.Command)
	if len(e.opts.Arguments) > 0 {
		result = append(result, e.opts.Arguments...)
	}

	// craft complete result
	return result, nil
}

// create an exec.Cmd to run our process tree
func (e *exe) prepare(vars, status *os.File, fd, uid, gid int) (*exec.Cmd, error) {
	params, err := e.parameters(uid, gid)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(params[0], params[1:]...)
	cmd.Stdout = nil // nsenter and unshare do not log
	cmd.Stderr = nil // nsenter and unshare do not log
	cmd.Env = helperEnv
	cmd.ExtraFiles = []*os.File{vars, status} // environmentFD, statusFD
	cmd.Dir = e.env.TaskDir
	cmd.SysProcAttr = &syscall.SysProcAttr{
		UseCgroupFD: true, // clone directly into cgroup
		CgroupFD:    fd,   // cgroup file descriptor
		Setpgid:     true, // ignore signals sent to nomad
	}
	return cmd, nil
}

// set resource constraints via cgroups
func (e *exe) constrain() error {
	// set cpu bandwidth
	if err := e.writeCG("cpu.max", fmt.Sprintf("%d 100000", e.env.CPUBandwidth)); err != nil {
		return err
	}

	// set memory limits
	switch e.env.MemoryMax {
	case 0:
		if err := e.writeCG("memory.max", fmt.Sprintf("%d", e.env.Memory)); err != nil {
			return err
		}
	default:
		if err := e.writeCG("memory.low", fmt.Sprintf("%d", e.env.Memory)); err != nil {
			return err
		}
		if err := e.writeCG("memory.max", fmt.Sprintf("%d", e.env.MemoryMax)); err != nil {
			return err
		}
	}

	// no swap unless the operator allows it; the file is missing when the
	// kernel does not account swap, then there is nothing to limit
	if !e.env.AllowSwap {
		if err := e.writeCG("memory.swap.max", "0"); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	// on an out of memory kill, stop the whole task rather than one process
	if err := e.writeCG("memory.oom.group", "1"); err != nil {
		return err
	}

	// limit the number of processes
	if e.env.PidsLimit > 0 {
		if err := e.writeCG("pids.max", strconv.FormatInt(e.env.PidsLimit, 10)); err != nil {
			return err
		}
	}
	return nil
}

func (e *exe) setOomScoreAdj(pid int) error {
	return os.WriteFile(
		fmt.Sprintf("/proc/%d/oom_score_adj", pid),
		[]byte(strconv.Itoa(int(e.env.OOMScoreAdj))),
		0644,
	)
}

var (
	memCacheRe = regexp.MustCompile(`file\s+(\d+)`)
)

func extractRe(s string) uint64 {
	matches := memCacheRe.FindStringSubmatch(s)
	if len(matches) != 2 {
		return 0
	}
	value, err := strconv.ParseInt(matches[1], 10, 64)
	if err != nil {
		return 0
	}
	return uint64(value)
}

func extractCPU(s string) (user, system, total resources.MicroSecond) {
	read := func(line string, i *resources.MicroSecond) {
		num := line[strings.Index(line, " ")+1:]
		v, _ := strconv.ParseInt(num, 10, 64)
		*i = resources.MicroSecond(v)
	}
	scanner := bufio.NewScanner(strings.NewReader(s))
	for scanner.Scan() {
		text := scanner.Text()
		switch {
		case strings.HasPrefix(text, "user_usec"):
			read(text, &user)
		case strings.HasPrefix(text, "system_usec"):
			read(text, &system)
		case strings.HasPrefix(text, "usage_usec"):
			read(text, &total)
		}
	}
	return
}

// blockPIDs blocks until there are no more live processes in the cgroup, and returns true
// if the timeout is exceeded or an error occurs.
func (e *exe) blockPIDs(timeout time.Duration) bool {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	abort := time.After(timeout)

	for {
		select {
		case <-ticker.C:
			count := e.currentPIDs()
			switch count {
			case 0:
				// processes are no longer running
				return false
			case -1:
				// failed to read cgroups file, issue force kill
				return true
			default:
				// processes are still running, wait longer
			}
		case <-abort:
			// timeout exceeded, issue force kill
			return true
		}
	}
}

// currentPIDs returns the number of live processes in the cgroup.
func (e *exe) currentPIDs() int {
	s, err := e.readCG("pids.current")
	if err != nil {
		return -1
	}
	if s == "" {
		return 0
	}
	i, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return i
}
