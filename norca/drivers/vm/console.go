// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

const (
	// consoleReplay is how much of the last output a user gets who comes later.
	consoleReplay = 64 * 1024

	// consoleLag is how far the log or a user can be behind before a part is missing.
	consoleLag = 1024 * 1024

	// missingText stands in the output where a part is missing.
	missingText = "\r\n[Norca: a part of the console output is missing here]\r\n"
)

var errAgentEnds = errors.New("the agent of the node ends")

// console has the output of the serial port of one VM. One goroutine reads the port and waits
// for nobody: a port that nobody reads stops the guest. The log and a user read from here, each
// at its own speed.
//
// What it carries can be secret. It goes only to the log of the task and to the user.
type console struct {
	input chan []byte // to the guest. Nobody takes it while the port is not open

	mu      sync.Mutex
	data    []byte // the last output
	begin   int64  // the position of data in all output
	hasGap  bool   // data ends with missingText
	end     error  // why nothing more comes
	changed chan struct{}
	log     *consoleReader // nil without a log
	user    *consoleUser   // nil without a user
}

// consoleReader is how far somebody has read. It needs the lock of the console.
type consoleReader struct {
	pos  int64
	text string // what comes before the output at pos
}

func newConsole(withLog bool) *console {
	c := &console{input: make(chan []byte), changed: make(chan struct{})}
	if withLog {
		c.log = &consoleReader{}
	}
	return c
}

// change is called with the lock after each change that somebody can wait for.
func (c *console) change() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// add takes output of the guest.
func (c *console) add(output []byte) {
	if len(output) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hasGap = false
	c.append(output)
}

// miss writes down that output is missing.
func (c *console) miss() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.hasGap {
		c.hasGap = true
		c.append([]byte(missingText))
	}
}

func (c *console) append(output []byte) {
	c.data = append(c.data, output...)
	end := c.begin + int64(len(c.data))
	keep := end - consoleReplay
	if c.log != nil {
		keep = min(keep, c.log.pos)
	}
	if c.user != nil {
		keep = min(keep, c.user.at.pos)
	}
	if keep = max(keep, end-consoleLag); keep > c.begin {
		c.data = c.data[keep-c.begin:] // the next append that needs space drops the rest
		c.begin = keep
	}
	c.change()
}

// finish says that nothing more comes, and why.
func (c *console) finish(why error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.end = why
	if c.user != nil {
		close(c.user.done)
	}
	c.change()
}

// next copies output for r into p. It is called with the lock.
func (c *console) next(r *consoleReader, p []byte) int {
	if r.pos < c.begin {
		r.pos, r.text = c.begin, missingText
	}
	if r.text != "" {
		n := copy(p, r.text)
		r.text = r.text[n:]
		return n
	}
	n := copy(p, c.data[r.pos-c.begin:])
	r.pos += int64(n)
	return n
}

// readLog is next for the log. It waits for output, and returns 0 at the end.
func (c *console) readLog(p []byte) int {
	for {
		c.mu.Lock()
		n, end, changed := c.next(c.log, p), c.end, c.changed
		c.mu.Unlock()
		if n > 0 || end != nil {
			return n
		}
		<-changed
	}
}

// consoleUser is one user of a console. It is what OpenConsole returns.
type consoleUser struct {
	c    *console
	at   consoleReader
	end  error         // why this user has ended. It needs the lock of the console
	done chan struct{} // closed when the user or the console has ended
}

// open gives the console to a user, and takes it from the one who has it.
func (c *console) open(takeOver bool) (*consoleUser, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.user != nil {
		if !takeOver {
			return nil, drivers.ErrConsoleInUse
		}
		c.leave(c.user, drivers.ErrConsoleTaken)
	}
	end := c.begin + int64(len(c.data))
	c.user = &consoleUser{c: c, at: consoleReader{pos: max(c.begin, end-consoleReplay)}, done: make(chan struct{})}
	if c.end != nil {
		close(c.user.done)
	}
	return c.user, nil
}

// leave ends a user. It is called with the lock. Only the first call counts.
func (c *console) leave(u *consoleUser, why error) {
	if u.end != nil {
		return
	}
	u.end = why
	if c.end == nil {
		close(u.done)
	}
	c.user = nil // it was u: nobody else gets the console before u has left
	c.change()
}

func (u *consoleUser) Read(p []byte) (int, error) {
	for {
		u.c.mu.Lock()
		n, err, changed := 0, u.end, u.c.changed
		if err == nil {
			if n = u.c.next(&u.at, p); n == 0 {
				err = u.c.end
			}
		}
		u.c.mu.Unlock()
		if n > 0 || err != nil {
			return n, err
		}
		<-changed
	}
}

// Write waits until the guest has taken what was written before.
func (u *consoleUser) Write(p []byte) (int, error) {
	select {
	case <-u.done:
	default:
		select {
		case <-u.done:
		case u.c.input <- bytes.Clone(p):
			return len(p), nil
		}
	}
	return 0, u.Err()
}

func (u *consoleUser) Done() <-chan struct{} { return u.done }

func (u *consoleUser) Err() error {
	u.c.mu.Lock()
	defer u.c.mu.Unlock()
	if u.end != nil {
		return u.end
	}
	return u.c.end
}

func (u *consoleUser) Close() error {
	u.c.mu.Lock()
	defer u.c.mu.Unlock()
	u.c.leave(u, io.ErrClosedPipe)
	return nil
}

// OpenConsole gives the console of a VM to a user.
func (d *Driver) OpenConsole(ctx context.Context, id string, takeOver bool) (drivers.Console, error) {
	t, err := d.taskOf(id)
	if err != nil {
		return nil, err
	}
	if t.hasEnded() {
		return nil, drivers.ErrTaskNotFound
	}
	host, _, err := d.awaitOpen(ctx, d.hostOpen)
	if err != nil {
		return nil, err
	}
	if _, ok := host.Hypervisor.(virt.Consoler); !ok {
		return nil, errors.New("the hypervisor of this node has no console")
	}
	user, err := t.console.open(takeOver)
	if err != nil {
		return nil, err
	}
	return user, nil
}

// serveConsole reads the console of a VM and writes its log until the VM or the agent ends.
func (d *Driver) serveConsole(t *task) {
	defer close(t.logged)
	// What is still on its way at the end gets a short time.
	limited, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-t.done:
		case <-d.ctx.Done():
		case <-limited.Done():
			return
		}
		select {
		case <-time.After(d.times.output):
			cancel()
		case <-limited.Done():
		}
	}()

	var log sync.WaitGroup
	if t.console.log != nil {
		log.Go(func() { d.writeLog(limited, t) })
	}
	d.readConsole(limited, t)
	if t.hasEnded() {
		t.console.finish(io.EOF)
	} else {
		t.console.finish(errAgentEnds)
	}
	log.Wait()
}

// readConsole opens the console, and opens it again if it breaks.
func (d *Driver) readConsole(limited context.Context, t *task) {
	wasOpen := false
	defer func() {
		if !wasOpen && t.hasEnded() {
			t.console.miss()
		}
	}()
	select {
	case <-d.hostOpen:
	case <-t.done:
		return
	case <-d.ctx.Done():
		return
	}
	consoler, ok := d.opened().Hypervisor.(virt.Consoler)
	if !ok {
		return
	}
	// The output from before was lost if an agent before this one started the VM.
	isMissing, told := t.cpu == nil, ""
	for !t.hasEnded() && d.ctx.Err() == nil {
		port, err := d.openPort(consoler, t)
		switch {
		case err != nil:
			if told != err.Error() {
				told = err.Error()
				d.log.Warn("the console of a VM is not open, trying again", "vm", t.vm.VMID, "error", err)
			}
		case port != nil:
			if isMissing {
				t.console.miss()
			}
			wasOpen, told = true, ""
			d.usePort(limited, t, port)
		}
		isMissing = true
		select {
		case <-time.After(d.times.look):
		case <-t.done:
		case <-d.ctx.Done():
		}
	}
}

// openPort returns nil if the VM is not that of the task any more.
func (d *Driver) openPort(consoler virt.Consoler, t *task) (port io.ReadWriteCloser, err error) {
	// It waits for the lock: at the start of a VM the first output comes soon.
	d.ifCurrent(d.ctx, t, func() {
		ctx, cancel := context.WithTimeout(d.ctx, d.times.console)
		defer cancel()
		port, err = consoler.OpenConsole(ctx, t.vm.VMID)
	})
	return port, err
}

// usePort reads the console until it breaks, which it does when the VM ends.
func (d *Driver) usePort(limited context.Context, t *task, port io.ReadWriteCloser) {
	broken := make(chan struct{})
	var work sync.WaitGroup
	work.Go(func() {
		defer port.Close()
		select {
		case <-broken:
		case <-d.ctx.Done():
		case <-limited.Done():
		}
	})
	work.Go(func() { // a guest that takes no input holds up only this
		for {
			select {
			case input := <-t.console.input:
				if _, err := port.Write(input); err != nil {
					port.Close()
					return
				}
			case <-broken:
				return
			}
		}
	})
	buf := make([]byte, 32*1024)
	for {
		n, err := port.Read(buf)
		t.console.add(buf[:n])
		if err != nil {
			break
		}
	}
	close(broken)
	work.Wait()
}

// writeLog copies the console to the log of the task. The one who reads the log can be there
// later than the VM, and can go away and come back.
func (d *Driver) writeLog(limited context.Context, t *task) {
	var log io.WriteCloser
	var closeLog func()
	defer func() {
		if log != nil {
			closeLog()
		}
	}()
	tries := 0
	buf := make([]byte, 32*1024)
	for {
		text := buf[:t.console.readLog(buf)]
		if len(text) == 0 {
			return
		}
		for len(text) > 0 {
			var err error
			if log == nil {
				var opened io.WriteCloser
				if opened, err = d.openLog(t.cfg.StdoutPath); err == nil {
					// This ends also a write that nobody takes, when the time is over
					stop := context.AfterFunc(limited, func() { opened.Close() })
					log, closeLog = opened, func() { stop(); opened.Close() }
				}
			}
			if err == nil {
				var n int
				n, err = log.Write(text)
				text = text[n:]
			}
			if err == nil {
				tries = 0
				continue
			}
			if log != nil {
				closeLog()
				log = nil
			}
			if limited.Err() != nil {
				return
			}
			// After a restart of the agent the reader needs a moment
			if tries++; tries == 3 {
				d.log.Warn("the console of a VM does not get into the log of the task, trying again", "vm", t.vm.VMID, "error", err)
			}
			select {
			case <-time.After(d.times.look):
			case <-limited.Done():
			}
		}
	}
}
