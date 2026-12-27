// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package shim

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/util"
	"github.com/bacanoo-io/norca/norca/helper/subproc"
	"golang.org/x/sys/unix"
)

const (
	// SubCommand is the first argument to the clone of the nomad agent process
	// for invoking the exec2 driver sandbox shim.
	SubCommand = "exec2-shim"

	// environmentFD is the open file with the environment variables of the
	// command, a JSON list.
	environmentFD = 3

	// statusFD is the open file for the exit status of the command, which the
	// driver reads when it is no parent of the shim any more.
	statusFD = 4

	// ExitWrongArgs indicates the shim has terminated early due to recieving
	// the wrong expected arguments. We use a special return code here since logs
	// will not have been configured yet.
	ExitWrongArgs = 40

	// ExitBadLogging indicates the shim has terminated early due to being unable
	// to open stdout or stderr output files (fifos).
	ExitBadLogging = 41
)

// init is the entrypoint for the 'nomad e2e-shim' invocation of nomad
//
// The argument format is as follows,
//
// 0. nomad            <- the executable name
// 1. exec2-shim       <- this subcommand
// 2. true/false       <- include default unveil paths
// 3. <stdout path>    <- path to named pipe for standard output
// 4. <stderr path>    <- path to named pipe for standard error
// 5. <score>          <- oom_score_adj of the command
// 6. [mode:path, ...] <- list of additional unveil paths
// 7. --               <- sentinel between following commands
//
// The environment variables of the command come in an open file
// (environmentFD). The shim itself has a fixed environment: none of them may
// change what it does before the sandbox is on.
func init() {
	subproc.Do(SubCommand, func() int {
		// the command gets neither of the two files
		syscall.CloseOnExec(environmentFD)
		syscall.CloseOnExec(statusFD)
		code := run()
		_, _ = os.NewFile(statusFD, "status").WriteString(strconv.Itoa(code))
		return code
	})
}

func run() int {
	// we need to ignore the stop signal (which is sent to the entire
	// process group) so that we stay alive and can capture the exit code
	// of the child task process
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs)
	go func() {
		<-sigs // do nothing; say alive
	}()

	if n := len(os.Args); n <= 5 {
		subproc.Print("failed to invoke e2e-shim with sufficient args: %d", n)
		return ExitWrongArgs
	}

	vars, err := readEnvironment(os.NewFile(environmentFD, "environment"))
	if err != nil {
		subproc.Print("failed to read the environment of the task: %v", err)
		return ExitWrongArgs
	}

	// get the unveil paths and the rest of the command(s) to run
	// from our command arguments
	args := os.Args[6:] // chop off 'nomad exec2-shim <defaults> <stdout> <stderr> <score>'
	defaults := os.Args[2] == "true"
	outPipePath := os.Args[3]
	errPipePath := os.Args[4]
	paths, commands := split(args)
	if len(commands) == 0 {
		subproc.Print("failed to invoke exec2-shim without a command")
		return ExitWrongArgs
	}
	paths = append(paths, unveilOutput(outPipePath), unveilOutput(errPipePath))

	stdout, stderr, err := util.OpenPipes(outPipePath, errPipePath)
	if err != nil {
		subproc.Print("failed to open output pipes: %v", err)
		return ExitBadLogging
	}

	// give ourselves a way to write to the stderr pipe for printing fatal errors
	debug := func(format string, args ...any) {
		_, _ = io.WriteString(stderr, fmt.Sprintf(format+"\n", args...))
	}

	if err := setOOMScoreAdj(os.Args[5]); err != nil {
		debug("unable to set oom_score_adj: %v", err)
		return subproc.ExitFailure
	}

	// use landlock to isolate this process and child processes to the
	// set of given filepaths
	if err := lockdown(defaults, paths); err != nil {
		debug("unable to lockdown: %v", err)
		return subproc.ExitFailure
	}

	// the command runs as the same user; it must not reach into this
	// process and write another exit status
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		debug("unable to protect the sandbox: %v", err)
		return subproc.ExitFailure
	}

	// a command that runs as root is held by the sandbox as any other
	if err := dropCapabilities(); err != nil {
		debug("unable to drop the capabilities: %v", err)
		return subproc.ExitFailure
	}

	// locate the absolute path for the task command, as this must be
	// the first argument to the execve(2) call that follows
	//
	// this is the first use of the environment of the task: the sandbox is on
	setPath(vars)
	cmdpath, err := exec.LookPath(commands[0])
	if err != nil {
		debug("failed to locate command %q: %v", commands[0], err)
		return subproc.ExitNotRunnable
	}

	// invoke the task command with its args
	cmd := exec.Command(cmdpath, commands[1:]...)
	cmd.Env = vars
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	defer func() {
		_ = stdout.Close()
		_ = stderr.Close()
	}()
	err = cmd.Run()
	if exit := new(exec.ExitError); err != nil && !errors.As(err, &exit) {
		debug("failed to run command %q: %v", commands[0], err)
		return subproc.ExitNotRunnable
	}
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal()) // as a shell tells it
	}
	return cmd.ProcessState.ExitCode()
}

// dropCapabilities takes all capabilities from root, for good: the bounding set is empty too, so
// no program gets them back. Another user has none. They belong to a thread, and a command has
// those of the thread that starts it, which is therefore this one from here on.
func dropCapabilities() error {
	if os.Getuid() != 0 {
		return nil
	}
	runtime.LockOSThread()
	for c := uintptr(0); ; c++ {
		if err := unix.Prctl(unix.PR_CAPBSET_DROP, c, 0, 0, 0); errors.Is(err, unix.EINVAL) && c > 0 {
			break // the kernel has no more
		} else if err != nil {
			return err
		}
	}
	if err := unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0); err != nil {
		return err
	}
	var none [2]unix.CapUserData
	return unix.Capset(&unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}, &none[0])
}

// setOOMScoreAdj sets how likely the kernel ends the command when the node runs out of memory.
// Without it the command would have the value of the agent, which is often protected. Lowering a
// value takes a right that the command does not have: one that is higher than asked for stays.
func setOOMScoreAdj(score string) error {
	const file = "/proc/self/oom_score_adj"
	err := os.WriteFile(file, []byte(score), 0)
	if errors.Is(err, os.ErrPermission) {
		if b, readErr := os.ReadFile(file); readErr == nil {
			now, nowErr := strconv.Atoi(strings.TrimSpace(string(b)))
			want, wantErr := strconv.Atoi(score)
			if nowErr == nil && wantErr == nil && now >= want {
				return nil
			}
		}
	}
	return err
}

// readEnvironment reads and closes the file with the environment variables of the command.
func readEnvironment(f *os.File) ([]string, error) {
	if f == nil {
		return nil, os.ErrInvalid
	}
	defer func() { _ = f.Close() }()
	vars := []string{} // nil would be the environment of the shim
	err := json.NewDecoder(f).Decode(&vars)
	return vars, err
}

// setPath makes the PATH of the task the one in which its command is looked up.
func setPath(vars []string) {
	_ = os.Unsetenv("PATH")
	for _, v := range vars {
		if path, ok := strings.CutPrefix(v, "PATH="); ok {
			_ = os.Setenv("PATH", path)
		}
	}
}

// unveilOutput returns the path of an output of the task with its mode. The null device, the
// output of a task without logs, is also one that programs read.
func unveilOutput(path string) string {
	if path == os.DevNull {
		return "rw:" + path
	}
	return "w:" + path
}
