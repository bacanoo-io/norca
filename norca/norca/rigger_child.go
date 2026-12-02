// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dustin/go-humanize"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"
)

// The process of the evaluations (design/rig-integration.md 4.6d): a server
// evaluates the modules and stacks of an operation (a plan or an apply of a
// stack, an install) in a process of its own, the norca binary run again as
// the hidden command rigger-evaluate. A stack overflow or an allocation past
// the memory of that process ends it, and the operation fails; the server
// goes on. The engine of the operation starts the process at its first
// evaluation, sends it all the evaluations of the operation, and ends it at
// the end of the operation (rigger.WithChildEvaluation, Engine.Close).
//
// On Linux the process bounds its memory itself before it reads a request:
// RLIMIT_AS (the address space it has then, plus the memory) and GOMEMLIMIT.
// On every system it lowers its maximum stack, and the server kills it when
// one evaluation takes longer than the time. A process that can't be started
// fails the operation; the server never evaluates in its own process
// instead.

// RiggerProcessLimits bound the process a server evaluates the modules and
// stacks of an operation in: the memory it may take beyond what it has when
// it starts (on Linux), and the time one evaluation may take before the
// server kills it. A limit that is not positive is the default
// (riggerProcessDefaults).
type RiggerProcessLimits struct {
	// Memory bounds the memory of the evaluation process in bytes, as its
	// RLIMIT_AS (on top of the address space it has when it starts) and its
	// GOMEMLIMIT; on Linux only. An eighth of it, at least 8 MiB and at most
	// 256 MiB, bounds its stack.
	Memory int64
	// Time bounds one evaluation: from the request to the first byte of its
	// answer. The server kills a process that takes longer.
	Time time.Duration
}

// The defaults of RiggerProcessLimits.
const (
	riggerProcessMemory = 1 << 30
	riggerProcessTime   = time.Minute
)

// The settings of the server configuration that set RiggerProcessLimits,
// named in the error of an evaluation past one of them.
const (
	riggerMemorySetting = "rigger.evaluation_max_memory of the server configuration"
	riggerTimeSetting   = "rigger.evaluation_max_time of the server configuration"
)

// riggerProcessDefaults returns limits with the defaults for those that are
// not positive.
func riggerProcessDefaults(l RiggerProcessLimits) RiggerProcessLimits {
	if l.Memory <= 0 {
		l.Memory = riggerProcessMemory
	}

	if l.Time <= 0 {
		l.Time = riggerProcessTime
	}

	return l
}

// The bounds of the maximum stack of the process.
const (
	riggerStackMin = 8 << 20
	riggerStackMax = 256 << 20
)

// riggerChildStack is the maximum stack of a process of memory bytes: an
// eighth of it, at least 8 MiB and at most 256 MiB. Growing a stack copies
// it, so a stack takes up to one and a half times its size.
func riggerChildStack(memory int64) int {
	return int(min(max(memory/8, riggerStackMin), riggerStackMax))
}

// RiggerChildCommand is the hidden command of the process of the
// evaluations: norca rigger-evaluate -memory <bytes>.
const RiggerChildCommand = "rigger-evaluate"

// riggerChildArgs is the command line of the process of the evaluations
// after the binary exe. A Go test binary runs its tests unless its TestMain
// serves (RiggerEvaluationChild): it is told to run none, so that a package
// whose tests start a server without that TestMain gets an evaluation that
// fails instead of the tests run again in each process.
func riggerChildArgs(exe string, memory int64) []string {
	args := []string{RiggerChildCommand, "-memory", strconv.FormatInt(memory, 10)}

	if strings.HasSuffix(strings.TrimSuffix(filepath.Base(exe), ".exe"), ".test") {
		args = append([]string{"-test.run=^$"}, args...)
	}

	return args
}

// riggerChildEvaluation is the option of the engines of the operations of
// this server: they evaluate in the process of riggerProcessStarter, and
// wait for an answer as long as the server lets the process take
// (rigger.evaluation_max_time) plus the transfer time of the library.
func (s *Server) riggerChildEvaluation() rigger.Option {
	limits := riggerProcessDefaults(s.config.RiggerProcessLimits)

	return rigger.WithChildEvaluation(riggerProcessStarter(limits), rigger.WithChildTimeLimit(limits.Time))
}

// riggerProcessStarter starts the process of the evaluations of an engine of
// this server: this binary, run again as the hidden command.
func riggerProcessStarter(limits RiggerProcessLimits) rigger.ProcessStarter {
	return func(context.Context) (rigger.EvaluationProcess, error) {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("finding the norca binary: %w", err)
		}

		return startRiggerChild(exe, riggerChildArgs(exe, limits.Memory), limits)
	}
}

// riggerStderrHead is what is kept of the error stream of the process: the
// beginning, where the Go runtime says why it ended before the stacks of its
// goroutines.
const riggerStderrHead = 64 << 10

// riggerCloseWait is how long a process that waits for a request gets to end
// by itself when its requests are closed, before it is killed.
const riggerCloseWait = 5 * time.Second

// The causes of the end of a process of the evaluations.
var (
	errRiggerChildTime   = errors.New("it was killed after the time limit")
	errRiggerChildMemory = errors.New("out of memory")
	errRiggerChildStack  = errors.New("a stack overflow")
)

// riggerChild is a process of the evaluations (rigger.EvaluationProcess): it
// reads the requests written to it and answers on what is read from it. The
// time of an evaluation runs from the first write of a request to the first
// byte of its answer; past it the process is killed.
type riggerChild struct {
	cmd    *exec.Cmd
	stdin  *os.File
	stdout *os.File
	stderr *headBuffer
	limits RiggerProcessLimits

	// exited is closed when the process ended; waitErr is then how.
	exited  chan struct{}
	waitErr error

	closeStdin sync.Once
	waitOnce   sync.Once
	cause      error

	mu          sync.Mutex
	isBusy      bool
	timer       *time.Timer
	hasTimedOut bool
}

var _ rigger.EvaluationProcess = (*riggerChild)(nil)

// startRiggerChild starts exe with args as a process of the evaluations.
// The process has the environment of the server: an evaluation reads none
// (design 12.4), and the packages of the binary may read it when they start.
func startRiggerChild(exe string, args []string, limits RiggerProcessLimits) (_ *riggerChild, err error) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}

	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()

		return nil, err
	}

	// The ends of the child are closed here once it has them; the ends of
	// the server only when the start failed.
	defer func() {
		_ = stdinR.Close()
		_ = stdoutW.Close()

		if err != nil {
			_ = stdinW.Close()
			_ = stdoutR.Close()
		}
	}()

	c := &riggerChild{
		cmd:    exec.Command(exe, args...), //nolint:gosec // G204: the binary of this server, run as its hidden command
		stdin:  stdinW,
		stdout: stdoutR,
		stderr: &headBuffer{limit: riggerStderrHead},
		limits: limits,
		exited: make(chan struct{}),
	}

	c.cmd.Stdin, c.cmd.Stdout, c.cmd.Stderr = stdinR, stdoutW, c.stderr

	if err := c.cmd.Start(); err != nil {
		return nil, err
	}

	go func() {
		c.waitErr = c.cmd.Wait()
		close(c.exited)
	}()

	return c, nil
}

// Write writes a request, or a part of one; the first write of a request
// starts its time.
func (c *riggerChild) Write(p []byte) (int, error) {
	c.mu.Lock()
	if !c.isBusy {
		c.isBusy = true
		c.timer = time.AfterFunc(c.limits.Time, c.expire)
	}
	c.mu.Unlock()

	return c.stdin.Write(p)
}

// Read reads an answer, or a part of one; the first byte of an answer ends
// the time of its evaluation.
func (c *riggerChild) Read(p []byte) (int, error) {
	n, err := c.stdout.Read(p)
	if n > 0 {
		c.mu.Lock()
		if c.isBusy {
			c.isBusy = false
			c.timer.Stop()
		}
		c.mu.Unlock()
	}

	return n, err
}

// expire kills a process whose evaluation took longer than the time.
func (c *riggerChild) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.isBusy {
		return
	}

	c.hasTimedOut = true
	c.kill()
}

// kill kills the process; one that ended already stays as it ended.
func (c *riggerChild) kill() {
	_ = c.cmd.Process.Kill()
}

// Close closes the requests: a process that waits for one ends by itself
// (or is killed after riggerCloseWait), one that evaluates is killed at
// once.
func (c *riggerChild) Close() error {
	var err error

	c.closeStdin.Do(func() { err = c.stdin.Close() })

	c.mu.Lock()
	busy := c.isBusy
	c.mu.Unlock()

	if busy {
		c.kill()

		return err
	}

	select {
	case <-c.exited:
	case <-time.After(riggerCloseWait):
		c.kill()
	}

	return err
}

// Wait waits until the process ended and says why it ended: nil for a
// process that ended by itself after its requests were closed.
func (c *riggerChild) Wait() error {
	c.waitOnce.Do(func() {
		<-c.exited

		c.mu.Lock()
		if c.timer != nil {
			c.timer.Stop()
		}

		timedOut, busy := c.hasTimedOut, c.isBusy
		c.mu.Unlock()

		_ = c.stdout.Close()

		switch {
		case timedOut:
			c.cause = fmt.Errorf("%w of %s (%s)", errRiggerChildTime, c.limits.Time, riggerTimeSetting)
		case c.waitErr != nil:
			c.cause = riggerChildCause(c.stderr.String(), c.waitErr, c.limits)
		case busy:
			c.cause = errors.New("it ended without an answer")
		}
	})

	return c.cause
}

// riggerChildCause names why a process of the evaluations ended with err,
// from what it wrote on its error stream: the Go runtime says "fatal error:
// stack overflow" for a stack past its maximum, and "out of memory" or
// "cannot allocate memory" for an allocation past the address space; a
// thread it can't make is out of memory too, and so is the shadow memory of
// a binary built with -race that the address space does not hold.
func riggerChildCause(stderr string, err error, limits RiggerProcessLimits) error {
	lines := strings.Split(stderr, "\n")

	fatal := ""
	if i := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "fatal error: ") }); i >= 0 {
		fatal = strings.TrimSpace(lines[i])
	}

	stack := strings.Contains(stderr, "goroutine stack exceeds") || fatal == "fatal error: stack overflow"

	memory := false
	for _, s := range []string{
		"out of memory", "cannot allocate memory", "failed to create new OS thread", "pthread_create failed",
		"too many address space collisions for -race mode",
	} {
		memory = memory || strings.Contains(stderr, s)
	}

	switch {
	case stack:
		return fmt.Errorf("%w: the evaluation went deeper than a stack of %s", errRiggerChildStack,
			humanize.IBytes(uint64(riggerChildStack(limits.Memory)))) //nolint:gosec // G115: a positive size
	case memory && riggerMemoryLimited:
		return fmt.Errorf("%w: the evaluation needed more than %s (%s)", errRiggerChildMemory,
			humanize.IBytes(uint64(limits.Memory)), riggerMemorySetting) //nolint:gosec // G115: a positive size
	case memory:
		return fmt.Errorf("%w: %s", errRiggerChildMemory, cmp.Or(fatal, firstLine(lines)))
	}

	if detail := cmp.Or(fatal, firstLine(lines)); detail != "" {
		return fmt.Errorf("it ended with %v: %s", err, detail)
	}

	return fmt.Errorf("it ended with %v", err)
}

// firstLine is the first line of lines that is not empty.
func firstLine(lines []string) string {
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" {
			return l
		}
	}

	return ""
}

// headBuffer keeps the first limit bytes written to it and drops the rest.
type headBuffer struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func (b *headBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if room := b.limit - len(b.buf); room > 0 {
		b.buf = append(b.buf, p[:min(room, len(p))]...)
	}

	return len(p), nil
}

func (b *headBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return string(b.buf)
}

// riggerEvaluationOptions are the options of the evaluations of the engines
// of a server, which the process of the evaluations takes too: the decoders,
// the checker of the resources and the kinds of Norca, so that the process
// refuses what the server refuses.
func riggerEvaluationOptions() []rigger.Option {
	return []rigger.Option{
		rigger.WithJobDecoder(norcaapi.JobDecoder{}),
		rigger.WithResourceDecoder(norcaapi.ResourceDecoder{}),
		rigger.WithResourceChecker(norcaapi.ResourceChecker{}),
		rigger.WithKinds(norcaapi.Kinds()...),
	}
}

// limitRiggerChild sets the limits of this process as a process of the
// evaluations of memory bytes: its maximum stack, and on Linux its address
// space and the soft limit of its heap (limitRiggerMemory).
func limitRiggerChild(memory int64) error {
	debug.SetMaxStack(riggerChildStack(memory))

	return limitRiggerMemory(memory)
}

// RunRiggerEvaluations is the hidden command rigger-evaluate: the process a
// server evaluates the modules and stacks of an operation in. It takes the
// memory it may take (-memory, in bytes), sets its limits before it reads a
// request (limitRiggerChild), and answers the requests read from stdin on
// stdout until stdin ends. It returns the exit code: 0 when stdin ended, 1
// for an error, which it writes to stderr.
func RunRiggerEvaluations(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	memory, ok := parseRiggerChildArgs(args, stderr)
	if !ok {
		return 1
	}

	return serveRiggerChild(ctx, memory, stdin, stdout, stderr)
}

// ServeRiggerEvaluations is RunRiggerEvaluations on the standard streams of
// this process: the hidden command. What writes to os.Stdout once it serves
// goes to stderr, so that nothing but the answers reaches the server. The
// options opts come after those of the engines of the servers
// (riggerEvaluationOptions): the hidden command gives none, a test may give
// a checker of its own.
func ServeRiggerEvaluations(args []string, opts ...rigger.Option) int {
	memory, ok := parseRiggerChildArgs(args, os.Stderr)
	if !ok {
		return 1
	}

	out := os.Stdout
	os.Stdout = os.Stderr

	return serveRiggerChild(context.Background(), memory, os.Stdin, out, os.Stderr, opts...)
}

// parseRiggerChildArgs reads the command line of the hidden command: the
// memory, a positive number of bytes. An error goes to stderr.
func parseRiggerChildArgs(args []string, stderr io.Writer) (int64, bool) {
	flags := flag.NewFlagSet(RiggerChildCommand, flag.ContinueOnError)
	flags.SetOutput(stderr)

	memory := flags.Int64("memory", 0, "the memory this process may take, in bytes")
	if err := flags.Parse(args); err != nil {
		return 0, false
	}

	if flags.NArg() > 0 {
		fmt.Fprintf(stderr, "%s takes no arguments, not %s\n", RiggerChildCommand, strings.Join(flags.Args(), " "))

		return 0, false
	}

	if *memory <= 0 {
		fmt.Fprintln(stderr, "-memory must be a positive number of bytes")

		return 0, false
	}

	return *memory, true
}

// serveRiggerChild sets the limits of this process and serves, with the
// options of the engines of the servers and then opts.
func serveRiggerChild(ctx context.Context, memory int64, stdin io.Reader, stdout, stderr io.Writer, opts ...rigger.Option) int {
	if err := limitRiggerChild(memory); err != nil {
		fmt.Fprintf(stderr, "setting the limits of the evaluation process: %v\n", err)

		return 1
	}

	// The process logs nothing: its error stream is where the server reads
	// why it ended.
	served := append(riggerEvaluationOptions(), rigger.WithLogger(slog.New(slog.DiscardHandler)))
	served = append(served, opts...)

	if err := rigger.ServeEvaluations(ctx, stdin, stdout, served...); err != nil {
		fmt.Fprintln(stderr, err)

		return 1
	}

	return 0
}

// RiggerEvaluationChild serves as the process of the evaluations when args
// (the command line after the binary) name the hidden command, and returns
// its exit code. The TestMain of a package whose tests start servers that
// run Rigger operations calls it: os.Executable is the test binary there.
// The options opts come after those of the servers (ServeRiggerEvaluations).
func RiggerEvaluationChild(args []string, opts ...rigger.Option) (int, bool) {
	i := slices.Index(args, RiggerChildCommand)
	if i < 0 {
		return 0, false
	}

	return ServeRiggerEvaluations(args[i+1:], opts...), true
}
