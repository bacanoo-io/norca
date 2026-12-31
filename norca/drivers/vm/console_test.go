// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt/virttest"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// logPipe is the log of a task, as the collector of the logs has it.
type logPipe struct {
	mu    sync.Mutex
	text  bytes.Buffer
	opens int
	open  int           // the writers that are not closed
	fail  error         // of an open or a write
	stuck chan struct{} // if not nil, nobody reads until it is closed
}

func (p *logPipe) set(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
}

func (p *logPipe) String() string {
	synctest.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.text.String()
}

type logWriter struct {
	*logPipe
	closed chan struct{}
	once   sync.Once
}

func (w *logWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	stuck := w.stuck
	w.mu.Unlock()
	select {
	case <-w.closed:
		return 0, os.ErrClosed
	default:
	}
	if stuck != nil {
		select {
		case <-stuck:
		case <-w.closed:
			return 0, os.ErrClosed
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fail != nil {
		return 0, w.fail
	}
	return w.text.Write(b)
}

func (w *logWriter) Close() error {
	w.once.Do(func() {
		close(w.closed)
		w.set(func() { w.open-- })
	})
	return nil
}

// logsTo lets an agent write the logs of its tasks to p.
func (a *agent) logsTo(p *logPipe) *agent {
	a.openLog = func(string) (io.WriteCloser, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.opens++
		if p.fail != nil {
			return nil, p.fail
		}
		p.open++
		return &logWriter{logPipe: p, closed: make(chan struct{})}, nil
	}
	a.t.Cleanup(func() {
		a.stop()
		p.set(func() { must.Zero(a.t, p.open, must.Sprint("the log is still open")) })
	})
	return a
}

func withLog(cfg *drivers.TaskConfig, _ *TaskConfig) { cfg.StdoutPath = "log" }

// print lets the guest of a task write to its serial port.
func (h *host) print(t *testing.T, cfg *drivers.TaskConfig, text string) {
	t.Helper()
	synctest.Wait()
	guest := h.Console(vmOf(cfg))
	must.NotNil(t, guest, must.Sprint("nobody reads the serial port"))
	_, err := io.WriteString(guest, text)
	must.NoError(t, err)
	synctest.Wait()
}

// screen is what a user sees.
type screen struct {
	io.ReadWriteCloser
	mu   sync.Mutex
	text bytes.Buffer
	end  error
}

func (s *screen) read() {
	buf := make([]byte, 50) // less than missingText
	for {
		n, err := s.Read(buf)
		s.mu.Lock()
		s.text.Write(buf[:n])
		s.end = err
		s.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (s *screen) String() string {
	synctest.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.text.String()
}

func (s *screen) ended() error {
	synctest.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.end
}

func (a *agent) open(id string, takeOver bool) *screen {
	a.t.Helper()
	console, err := a.OpenConsole(a.t.Context(), id, takeOver)
	must.NoError(a.t, err)
	s := &screen{ReadWriteCloser: console}
	go s.read()
	a.t.Cleanup(func() { console.Close() })
	return s
}

// Each byte goes to the log and to the user, and what the user types goes to the guest.
func TestHub_LogAndUser(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		log := &logPipe{}
		a := newAgent(t, h).logsTo(log)
		cfg := newConfig(t, h, withLog)
		a.start(cfg)
		h.print(t, cfg, "GRUB\r\n") // the first output, while nobody has asked yet
		user := a.open(cfg.ID, false)
		h.print(t, cfg, "login: ")
		must.Eq(t, "GRUB\r\nlogin: ", user.String())
		must.Eq(t, "GRUB\r\nlogin: ", log.String())
		must.Eq(t, 1, log.opens)

		_, err := io.WriteString(user, "root\r")
		must.NoError(t, err)
		got := make([]byte, 100)
		n, err := h.Console(vmOf(cfg)).Read(got)
		must.NoError(t, err)
		must.Eq(t, "root\r", string(got[:n]))
		must.Eq(t, "GRUB\r\nlogin: ", log.String()) // it is the guest that shows it, or not

		// What the user leaves goes on without him
		must.NoError(t, user.Close())
		must.ErrorIs(t, user.ended(), io.ErrClosedPipe)
		_, err = user.Write([]byte("x"))
		must.ErrorIs(t, err, io.ErrClosedPipe)
		must.NoError(t, user.Close())
		h.print(t, cfg, "later")
		must.Eq(t, "GRUB\r\nlogin: later", log.String())
		must.Eq(t, "GRUB\r\nlogin: later", a.open(cfg.ID, false).String())
	})
}

// A user who comes later sees the last 64 KiB.
func TestHub_Replay(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		log := &logPipe{}
		a := newAgent(t, h).logsTo(log)
		cfg := newConfig(t, h, withLog)
		a.start(cfg)
		text := strings.Repeat("0123456789", 20_000)
		h.print(t, cfg, text)
		must.Eq(t, len(text), len(log.String()))
		must.Eq(t, text[len(text)-64*1024:], a.open(cfg.ID, false).String())
	})
}

// The log and the VM do not wait for a user who takes nothing. He misses a part, and sees that.
func TestHub_SlowClientDoesNotStopTheLog(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		log := &logPipe{}
		a := newAgent(t, h).logsTo(log)
		cfg := newConfig(t, h, withLog)
		a.start(cfg)
		console, err := a.OpenConsole(t.Context(), cfg.ID, false)
		must.NoError(t, err)
		h.print(t, cfg, "first ")
		part := strings.Repeat("0123456789abcdef", 4096)
		h.print(t, cfg, part)
		start := time.Now()
		for range 40 {
			h.print(t, cfg, part)
			synctest.Wait()
		}
		h.print(t, cfg, "last")
		must.Zero(t, time.Since(start))
		must.Eq(t, 6+41*len(part)+4, len(log.String()))
		must.StrNotContains(t, log.String(), "missing")

		user := &screen{ReadWriteCloser: console}
		go user.read()
		must.Eq(t, missingText+strings.Repeat(part, 16)[4:]+"last", user.String())
		h.print(t, cfg, "!")
		must.StrHasSuffix(t, "last!", user.String())
		must.NoError(t, console.Close())
	})
}

// The same the other way round, and the end of the task does not wait long for a log that
// nobody takes.
func TestHub_SlowLog(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		log := &logPipe{stuck: make(chan struct{})}
		a := newAgent(t, h).logsTo(log)
		cfg := newConfig(t, h, withLog)
		a.start(cfg)
		user := a.open(cfg.ID, false)
		h.print(t, cfg, "one ")
		h.print(t, cfg, "two")
		must.Eq(t, "one two", user.String())
		result := a.wait(cfg.ID)
		h.End(vmOf(cfg), virt.ReasonShutdown)
		start := time.Now()
		must.Eq(t, 0, mustEnd(t, result).ExitCode)
		must.LessEq(t, a.times.look+a.times.output, time.Since(start))
		must.Eq(t, "", log.String())

		// A new user does not get all that waits for the log, and the agent ends too
		cfg = newConfig(t, h, withLog)
		a.start(cfg)
		text := strings.Repeat("0123456789", 20_000)
		h.print(t, cfg, text)
		must.Eq(t, text[len(text)-64*1024:], a.open(cfg.ID, false).String())
		start = time.Now()
		a.stop()
		must.LessEq(t, a.times.output, time.Since(start))
	})
}

// The last output is in the log when the client hears of the end.
func TestHub_LastOutput(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		log := &logPipe{stuck: make(chan struct{})}
		a := newAgent(t, h).logsTo(log)
		cfg := newConfig(t, h, withLog)
		a.start(cfg)
		user := a.open(cfg.ID, false)
		h.print(t, cfg, "kernel panic")
		result := a.wait(cfg.ID)
		h.End(vmOf(cfg), virt.ReasonCrashed)
		go func() {
			time.Sleep(a.times.output / 2)
			close(log.stuck)
		}()
		start := time.Now()
		mustEnd(t, result)
		must.Eq(t, a.times.output/2, time.Since(start))
		log.mu.Lock()
		text := log.text.String()
		log.mu.Unlock()
		must.Eq(t, "kernel panic", text)
		must.Eq(t, "kernel panic", user.String())
		must.ErrorIs(t, user.ended(), io.EOF)
		_, err := user.Write([]byte("x"))
		must.ErrorIs(t, err, io.EOF)
		_, err = a.OpenConsole(t.Context(), cfg.ID, false)
		must.ErrorIs(t, err, drivers.ErrTaskNotFound)
		_, err = a.OpenConsole(t.Context(), "other", false)
		must.ErrorIs(t, err, drivers.ErrTaskNotFound)
	})
}

// One user at a time has the console, and the next one can take it.
func TestHub_SecondClient(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		first := a.open(cfg.ID, false)
		h.print(t, cfg, "login: ")
		_, err := a.OpenConsole(t.Context(), cfg.ID, false)
		must.ErrorIs(t, err, drivers.ErrConsoleInUse)
		must.EqError(t, err, "the console is in use")
		must.Eq(t, "login: ", first.String())
		must.NoError(t, first.ended())

		second := a.open(cfg.ID, true)
		must.ErrorIs(t, first.ended(), drivers.ErrConsoleTaken)
		_, err = first.Write([]byte("x"))
		must.ErrorIs(t, err, drivers.ErrConsoleTaken)
		h.print(t, cfg, "again")
		must.Eq(t, "login: again", second.String())
		must.Eq(t, "login: ", first.String())

		// The first one closes late, which takes nothing from the second one
		must.NoError(t, first.Close())
		_, err = a.OpenConsole(t.Context(), cfg.ID, false)
		must.ErrorIs(t, err, drivers.ErrConsoleInUse)
		must.NoError(t, second.Close())
		a.open(cfg.ID, true)
	})
}

// With console_log = false nothing is in the log, and the user sees all.
func TestHub_LogOff(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		log := &logPipe{}
		a := newAgent(t, h).logsTo(log)
		cfg := newConfig(t, h, withLog, func(_ *drivers.TaskConfig, c *TaskConfig) { c.ConsoleLog = false })
		handle := a.start(cfg)
		h.print(t, cfg, "secret")
		must.Eq(t, "secret", a.open(cfg.ID, false).String())

		a.stop()
		b := newAgent(t, h).logsTo(log)
		must.NoError(t, b.RecoverTask(handle))
		h.print(t, cfg, "secret")
		must.StrContains(t, b.open(cfg.ID, false).String(), "secret")
		result := b.wait(cfg.ID)
		h.End(vmOf(cfg), virt.ReasonShutdown)
		mustEnd(t, result)
		must.Eq(t, "", log.String())
		must.Zero(t, log.opens)
	})
}

// While the agent is away the output is lost. The log says so once, and goes on.
func TestHub_GapIsNamed(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		log := &logPipe{}
		a := newAgent(t, h).logsTo(log)
		cfg := newConfig(t, h, withLog)
		handle := a.start(cfg)
		h.print(t, cfg, "before")
		user := a.open(cfg.ID, false)
		a.stop()
		must.ErrorIs(t, user.ended(), errAgentEnds)
		must.Nil(t, h.Console(vmOf(cfg)))

		// The collector of the logs is there only after the task was recovered
		log.set(func() { log.fail = errTest })
		b := newAgent(t, h).logsTo(log)
		must.NoError(t, b.RecoverTask(handle))
		h.print(t, cfg, "after")
		time.Sleep(3 * time.Second)
		log.set(func() { log.fail = nil })
		time.Sleep(time.Minute)
		h.print(t, cfg, " that")
		must.Eq(t, "before"+missingText+"after that", log.String())
		must.Eq(t, missingText+"after that", b.open(cfg.ID, false).String())

		// The VM ends while no agent is there
		b.stop()
		h.End(vmOf(cfg), virt.ReasonShutdown)
		c := newAgent(t, h).logsTo(log)
		must.NoError(t, c.RecoverTask(handle))
		mustEnd(t, c.wait(cfg.ID))
		must.Eq(t, "before"+missingText+"after that"+missingText, log.String())
	})
}

// A hypervisor that is away, or a console that breaks, makes a gap too.
func TestHub_ConsoleBreaks(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		log := &logPipe{}
		a := newAgent(t, h).logsTo(log)
		h.Fail("OpenConsole", errTest)
		cfg := newConfig(t, h, withLog)
		a.start(cfg)
		user := a.open(cfg.ID, false)
		typed := make(chan error)
		go func() {
			_, err := io.WriteString(user, "early")
			typed <- err
		}()
		time.Sleep(10 * time.Second)
		must.Eq(t, 1, strings.Count(h.log.String(), errTest.Error()))
		h.Fail("OpenConsole", nil)
		time.Sleep(2 * time.Second)
		must.NoError(t, <-typed) // it waited for the console
		got := make([]byte, 5)
		_, err := io.ReadFull(h.Console(vmOf(cfg)), got)
		must.NoError(t, err)
		must.Eq(t, "early", string(got))
		h.print(t, cfg, "one")

		for range 3 { // without output in between it is one gap
			must.NoError(t, h.Console(vmOf(cfg)).(io.Closer).Close())
			time.Sleep(2 * time.Second)
		}
		h.print(t, cfg, "two")
		must.Eq(t, missingText+"one"+missingText+"two", log.String())
		must.Eq(t, missingText+"one"+missingText+"two", user.String())
	})
}

// A log that breaks is opened again, and nothing is missing in it.
func TestHub_LogBreaks(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		log := &logPipe{}
		a := newAgent(t, h).logsTo(log)
		cfg := newConfig(t, h, withLog)
		a.start(cfg)
		h.print(t, cfg, "one ")
		must.Eq(t, "one ", log.String())
		log.set(func() { log.fail = errTest })
		h.print(t, cfg, "two ")
		time.Sleep(5 * time.Second)
		log.set(func() { log.fail = nil })
		time.Sleep(5 * time.Second)
		h.print(t, cfg, "three")
		must.Eq(t, "one two three", log.String())
		must.Eq(t, 1, log.open)
		must.Eq(t, 1, strings.Count(h.log.String(), errTest.Error()))
		must.StrNotContains(t, h.log.String(), "three")
	})
}

// A guest that takes no input holds up nobody.
func TestHub_DeafGuest(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		user := a.open(cfg.ID, false)
		typed := make(chan error, 2)
		go func() {
			for range 2 {
				_, err := io.WriteString(user, "x")
				typed <- err
			}
		}()
		h.print(t, cfg, "still here")
		must.Eq(t, "still here", user.String())
		must.NoError(t, <-typed) // one is on its way to the guest
		next := a.open(cfg.ID, true)
		must.ErrorIs(t, <-typed, drivers.ErrConsoleTaken)
		must.Eq(t, "still here", next.String())
		start := time.Now()
		a.stop()
		must.Zero(t, time.Since(start))
		must.ErrorIs(t, next.ended(), errAgentEnds)
		must.True(t, h.Alive(vmOf(cfg)))
	})
}

// The next start of a task has the same VM ID, and a console of its own.
func TestHub_NextStart(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		log := &logPipe{}
		a := newAgent(t, h).logsTo(log)
		cfg := newConfig(t, h, withLog)
		a.start(cfg)
		h.print(t, cfg, "one ")
		user := a.open(cfg.ID, false)
		next := cfg.Copy()
		next.ID = cfg.AllocID + "/vm/2"
		a.start(next)
		must.ErrorIs(t, user.ended(), io.EOF)
		h.print(t, next, "two")
		must.Eq(t, "two", a.open(next.ID, false).String())
		must.Eq(t, "one two", log.String())
	})
}

// A hypervisor without a serial console runs VMs all the same.
func TestHub_NoConsole(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		h.hypervisor = struct{ virt.Hypervisor }{h.Fake}
		a := newAgent(t, h).logsTo(&logPipe{})
		cfg := newConfig(t, h, withLog)
		a.start(cfg)
		_, err := a.OpenConsole(t.Context(), cfg.ID, false)
		must.EqError(t, err, "the hypervisor of this node has no console")
		mustRun(t, a.wait(cfg.ID))
	})
}

// While somebody else works on the VM the console waits, and not longer. The first output of a
// VM comes soon.
func TestHub_OpensAtOnce(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		handle := a.start(cfg)
		a.stop()
		b := newAgent(t, h)
		unlock, _ := b.tryLock(vmOf(cfg))
		must.NoError(t, b.RecoverTask(handle))
		time.Sleep(b.times.look / 2)
		must.Nil(t, h.Console(vmOf(cfg)))
		unlock()
		synctest.Wait()
		must.NotNil(t, h.Console(vmOf(cfg)))
	})
}

// A console that hangs while it opens does not take the time from the guest that it has to shut
// down.
func TestHub_OpeningHangs(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		h.Hang("OpenConsole")
		cfg := newConfig(t, h)
		a.start(cfg)
		result := a.wait(cfg.ID)
		start, before := time.Now(), h.Calls("PowerOff")
		must.NoError(t, a.StopTask(cfg.ID, 5*time.Second, ""))
		must.LessEq(t, 3*time.Second, time.Since(start))
		must.Positive(t, h.Calls("ShutdownGuest"))
		must.Eq(t, before, h.Calls("PowerOff"))
		must.Zero(t, mustEnd(t, result).ExitCode)
	})
}

// A client can wait for the end without reading, whatever the end is.
func TestHub_Done(t *testing.T) {
	ci.Parallel(t)
	bubble(t, func(t *testing.T, h *host) {
		a := newAgent(t, h)
		cfg := newConfig(t, h)
		a.start(cfg)
		open := func(takeOver bool) drivers.Console {
			c, err := a.OpenConsole(t.Context(), cfg.ID, takeOver)
			must.NoError(t, err)
			return c
		}
		mustBeDone := func(c drivers.Console, want error) {
			t.Helper()
			synctest.Wait()
			select {
			case <-c.Done():
				must.ErrorIs(t, c.Err(), want)
			default:
				must.NoError(t, want)
				must.NoError(t, c.Err())
			}
		}
		first := open(false)
		h.print(t, cfg, "login: ")
		mustBeDone(first, nil)
		second := open(true)
		mustBeDone(first, drivers.ErrConsoleTaken)
		mustBeDone(second, nil)
		must.NoError(t, second.Close())
		mustBeDone(second, io.ErrClosedPipe)

		third := open(false)
		h.End(vmOf(cfg), virt.ReasonShutdown)
		mustBeDone(third, io.EOF)
		text := make([]byte, 100) // what came before the end is still there
		n, err := third.Read(text)
		must.NoError(t, err)
		must.Eq(t, "login: ", string(text[:n]))
		must.NoError(t, third.Close())
		mustBeDone(third, io.ErrClosedPipe)

		cfg = newConfig(t, h)
		a.start(cfg)
		last := open(false)
		a.stop()
		mustBeDone(last, errAgentEnds)
	})

	// Who comes in the last moment
	c := newConsole(false)
	c.finish(io.EOF)
	user, err := c.open(false)
	must.NoError(t, err)
	select {
	case <-user.Done():
		must.ErrorIs(t, user.Err(), io.EOF)
	default:
		t.Fatal("the end is not seen")
	}
	must.NoError(t, user.Close())
}

// openEnd is a hypervisor whose consoles stay open when the VM ends.
type openEnd struct {
	*virttest.Fake
	port, guest net.Conn
}

func (e openEnd) OpenConsole(context.Context, virt.VMID) (io.ReadWriteCloser, error) {
	return e.port, nil
}

// The end of the VM ends the console, whatever the hypervisor does.
func TestHub_EndsWithTheVM(t *testing.T) {
	ci.Parallel(t)
	mustEndSoon := func(t *testing.T, h *host, a *agent, cfg *drivers.TaskConfig) {
		user := a.open(cfg.ID, false)
		result := a.wait(cfg.ID)
		h.End(vmOf(cfg), virt.ReasonShutdown)
		start := time.Now()
		mustEnd(t, result)
		must.LessEq(t, a.times.look+a.times.output, time.Since(start))
		time.Sleep(a.times.call)
		must.ErrorIs(t, user.ended(), io.EOF)
	}
	t.Run("port stays open", func(t *testing.T) {
		bubble(t, func(t *testing.T, h *host) {
			e := openEnd{Fake: h.Fake}
			e.port, e.guest = net.Pipe()
			h.hypervisor = e
			a := newAgent(t, h)
			cfg := newConfig(t, h)
			a.start(cfg)
			mustEndSoon(t, h, a, cfg)
		})
	})
	t.Run("opening hangs", func(t *testing.T) {
		bubble(t, func(t *testing.T, h *host) {
			a := newAgent(t, h)
			release := h.Hang("OpenConsole")
			cfg := newConfig(t, h)
			a.start(cfg)
			mustEndSoon(t, h, a, cfg)
			release()
		})
	})
}
