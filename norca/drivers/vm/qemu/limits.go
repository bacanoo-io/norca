// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package qemu

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/dustin/go-humanize"
	"golang.org/x/sys/unix"
)

// toolLimits is what one run of qemu-img may take. The images that it reads are
// data of strangers.
type toolLimits struct {
	memory uint64        // address space, in bytes
	cpu    time.Duration // CPU time, in whole seconds
	text   int           // bytes on each of its two outputs
	short  time.Duration // for a run that reads or writes only the tables of a disk
	long   time.Duration // for a run that copies a disk
}

var defaultToolLimits = toolLimits{
	memory: 1 << 30,
	cpu:    10 * time.Minute,
	text:   1 << 20,
	short:  time.Minute,
	long:   time.Hour,
}

// errToolFile says that a program wanted to write a larger file than it may.
var errToolFile = errors.New("wrote a file of more than")

// toolCall is one run of a program.
type toolCall struct {
	dir  string // where it runs
	args []string
	time time.Duration
	file uint64 // how large a file may become that it writes
}

// limitScript sets the limits of its own process and then becomes the program.
// So the limits are there before the program does anything, and a limit that
// cannot be set starts nothing. Limits set from here on a process that runs
// already would come too late. The arguments of the script are the limits in
// the units of ulimit, and then the program with its own arguments. They are
// never read as text of the script.
//
// The hard limit of the CPU time is above the soft one, because at the soft one
// the signal names the reason.
const limitScript = `ulimit -c 0 && ulimit -v "$1" && ulimit -t "$(($2 + 5))" && ulimit -S -t "$2" && ulimit -f "$3" && shift 3 && exec "$@"`

// run runs a program with limits and returns what it wrote to its standard
// output. No process of it is left after that, unless one hid from its group on
// purpose. If the agent is killed, the kernel ends the program.
func (l *toolLimits) run(ctx context.Context, program string, c toolCall) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limited, cancel := context.WithTimeoutCause(ctx, c.time, fmt.Errorf("took longer than %s", c.time))
	defer cancel()
	limited, stop := context.WithCancelCause(limited)
	defer stop(nil)

	tooMuch := func() {
		stop(fmt.Errorf("wrote more than %s of text", humanize.IBytes(uint64(l.text))))
	}
	stdout, stderr := &toolOutput{limit: l.text, full: tooMuch}, &toolOutput{limit: l.text, full: tooMuch}

	args := []string{
		"-c", limitScript, "sh",
		strconv.FormatUint(l.memory/1024, 10),
		strconv.FormatInt(int64(l.cpu/time.Second), 10),
		strconv.FormatUint(c.file/512, 10),
		program,
	}
	cmd := exec.Command("/bin/sh", append(args, c.args...)...)
	cmd.Dir = c.dir
	// Nothing of the environment of the agent. The one variable is for the C
	// library: it reserves 64 MiB of address space for each thread that has an
	// arena of its own, and the limit would be used up by that.
	cmd.Env = []string{"MALLOC_ARENA_MAX=2"}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.WaitDelay = 5 * time.Second

	// The kernel sends Pdeathsig when the thread ends that started the process.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting qemu-img: %w", err)
	}
	err := waitForGroup(limited, cmd)

	var status syscall.WaitStatus
	if cmd.ProcessState != nil {
		status, _ = cmd.ProcessState.Sys().(syscall.WaitStatus)
	}
	switch {
	case err == nil:
		return stdout.buf.Bytes(), nil
	case ctx.Err() != nil:
		err = ctx.Err()
	case limited.Err() != nil:
		return nil, fmt.Errorf("qemu-img %s %w", c.args[0], context.Cause(limited))
	case status.Signal() == unix.SIGXCPU:
		return nil, fmt.Errorf("qemu-img %s took more than %s of CPU time", c.args[0], l.cpu)
	case status.Signal() == unix.SIGXFSZ, bytes.Contains(stderr.buf.Bytes(), []byte("File too large")):
		// The threads of qemu-img that write take no signals. They get an error from
		// the kernel instead, and qemu-img ends with its text.
		return nil, fmt.Errorf("qemu-img %s %w %s", c.args[0], errToolFile, humanize.IBytes(c.file))
	case status.Signaled():
		// The usual end of a program that gets no memory.
		err = fmt.Errorf("%w (it may use %s of memory)", err, humanize.IBytes(l.memory))
	}
	// Only the text says this, and the caller has to know it: another pool can have
	// space. The program has no language of the host, see Env.
	switch said := bytes.ToLower(stderr.buf.Bytes()); {
	case bytes.Contains(said, []byte("no space left on device")):
		err = fmt.Errorf("%w (%w)", err, unix.ENOSPC)
	case bytes.Contains(said, []byte("quota exceeded")):
		err = fmt.Errorf("%w (%w)", err, unix.EDQUOT)
	}
	if text := toolText(stderr.buf.Bytes()); text != "" {
		return nil, fmt.Errorf("qemu-img %s: %w: %s", c.args[0], err, text)
	}
	return nil, fmt.Errorf("qemu-img %s: %w", c.args[0], err)
}

// waitForGroup waits for the end of a program that leads its own process group,
// and kills the group then, or when ctx ends. The program is collected last:
// until then nobody else can get the number of the group.
func waitForGroup(ctx context.Context, cmd *exec.Cmd) error {
	kill := func() { _ = unix.Kill(-cmd.Process.Pid, unix.SIGKILL) }
	killed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(killed)
		kill()
	})

	for {
		err := unix.Waitid(unix.P_PID, cmd.Process.Pid, nil, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if !stop() {
		<-killed
	}
	kill()
	return cmd.Wait()
}

// toolOutput keeps what a program writes, up to a limit. More than that ends
// the program.
type toolOutput struct {
	buf   bytes.Buffer
	limit int
	full  func()
}

func (o *toolOutput) Write(p []byte) (int, error) {
	if o.buf.Len()+len(p) > o.limit {
		o.full()
		return 0, errors.New("too much text")
	}
	return o.buf.Write(p)
}
