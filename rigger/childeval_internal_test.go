// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/rigger/internal/evalwire"
)

// silentProcess reads requests and never answers, until it is closed.
type silentProcess struct {
	r      *io.PipeReader
	w      *io.PipeWriter
	closed chan struct{}
}

func newSilentProcess() *silentProcess {
	r, w := io.Pipe()
	return &silentProcess{r: r, w: w, closed: make(chan struct{})}
}

func (p *silentProcess) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *silentProcess) Write(b []byte) (int, error) { return len(b), nil }

func (p *silentProcess) Close() error {
	select {
	case <-p.closed:
	default:
		close(p.closed)
		_ = p.w.CloseWithError(errors.New("killed"))
	}

	return nil
}

func (p *silentProcess) Wait() error {
	<-p.closed

	return errors.New("signal: killed")
}

// A child that does not answer within the limit is ended, and the call
// says so; the engine does not use it again.
func TestChildEvaluator_TimeLimit(t *testing.T) { //nolint:paralleltest // it shortens transferTime
	old := transferTime
	transferTime = 20 * time.Millisecond

	t.Cleanup(func() { transferTime = old })

	var proc *silentProcess

	c := &childEvaluator{start: func(context.Context) (EvaluationProcess, error) {
		proc = newSilentProcess()

		return proc, nil
	}}

	_, err := c.call(t.Context(), 10*time.Millisecond, &evalwire.Request{})
	if !errors.Is(err, ErrEvaluationProcess) || !strings.Contains(err.Error(), "no answer within 30ms") {
		t.Fatalf("err = %v, want no answer within the limit", err)
	}

	select {
	case <-proc.closed:
	default:
		t.Fatal("the silent child was not ended")
	}

	if c.proc != nil {
		t.Fatal("the ended child is still the engine's")
	}
}

// answerProcess answers each request with an empty answer at once; once
// closed, it reads and writes no more.
type answerProcess struct {
	in, out bytes.Buffer
	closed  atomic.Bool
}

func (p *answerProcess) Write(b []byte) (int, error) {
	if p.closed.Load() {
		return 0, io.ErrClosedPipe
	}

	return p.in.Write(b)
}

func (p *answerProcess) Read(b []byte) (int, error) {
	if p.closed.Load() {
		return 0, io.ErrClosedPipe
	}

	if p.out.Len() == 0 {
		var req evalwire.Request
		if err := evalwire.ReadFrame(&p.in, &req); err != nil {
			return 0, err
		}

		if err := evalwire.WriteFrame(&p.out, &evalwire.Response{}); err != nil {
			return 0, err
		}
	}

	return p.out.Read(b)
}

func (p *answerProcess) Close() error {
	p.closed.Store(true)

	return nil
}

func (p *answerProcess) Wait() error { return nil }

// A call that has its answer leaves the child to the calls after it: the
// end of the call's own context, as the call returns, does not end it.
func TestChildEvaluator_KeepsChildAfterAnswer(t *testing.T) {
	t.Parallel()

	var started atomic.Int32

	c := &childEvaluator{start: func(context.Context) (EvaluationProcess, error) {
		started.Add(1)

		return &answerProcess{}, nil
	}}

	for i := range 500 {
		if _, err := c.call(t.Context(), time.Minute, &evalwire.Request{}); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}

	if n := started.Load(); n != 1 {
		t.Errorf("started %d children, want 1", n)
	}
}

// slowProcess answers each request with an empty answer after delay.
type slowProcess struct {
	delay time.Duration
	r     *io.PipeReader
	w     *io.PipeWriter
	once  sync.Once
}

func newSlowProcess(delay time.Duration) *slowProcess {
	r, w := io.Pipe()

	return &slowProcess{delay: delay, r: r, w: w}
}

func (p *slowProcess) Read(b []byte) (int, error) { return p.r.Read(b) }

func (p *slowProcess) Write(b []byte) (int, error) {
	p.once.Do(func() {
		go func() {
			time.Sleep(p.delay)

			_ = evalwire.WriteFrame(p.w, &evalwire.Response{})
		}()
	})

	return len(b), nil
}

func (p *slowProcess) Close() error {
	_ = p.w.CloseWithError(errors.New("killed"))

	return nil
}

func (p *slowProcess) Wait() error { return nil }

// The time a call of the child gets is twice the evaluation limit, or the
// time limit of the host's process when the host gives one
// (WithChildTimeLimit), plus the transfer time: a host whose processes may
// take longer than the library's bound has its limit honoured.
func TestChildEvaluator_HostTimeLimit(t *testing.T) { //nolint:paralleltest // it shortens transferTime
	old := transferTime
	transferTime = 20 * time.Millisecond

	t.Cleanup(func() { transferTime = old })

	limits := DefaultLimits()
	limits.Duration = 10 * time.Millisecond

	engine := func(t *testing.T, opts ...ChildOption) *Engine {
		t.Helper()

		e, err := New(WithLimits(limits), WithChildEvaluation(func(context.Context) (EvaluationProcess, error) {
			return newSlowProcess(150 * time.Millisecond), nil
		}, opts...))
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = e.Close() })

		return e
	}

	// The library's bound: 2 x 10 ms, and 20 ms to transfer.
	lib := engine(t)
	if got := lib.callTime(); got != 20*time.Millisecond {
		t.Fatalf("callTime() = %s, want 20ms", got)
	}

	_, err := lib.child.call(t.Context(), lib.callTime(), &evalwire.Request{})
	if !errors.Is(err, ErrEvaluationProcess) || !strings.Contains(err.Error(), "no answer within 40ms") {
		t.Fatalf("err = %v, want no answer within 40ms", err)
	}

	// The host's limit of 300 ms: an answer after 150 ms is taken.
	host := engine(t, WithChildTimeLimit(300*time.Millisecond))
	if got := host.callTime(); got != 300*time.Millisecond {
		t.Fatalf("callTime() = %s, want 300ms", got)
	}

	if _, err := host.child.call(t.Context(), host.callTime(), &evalwire.Request{}); err != nil {
		t.Fatalf("an answer within the host's limit: %v", err)
	}

	// The default limits and a host limit of 90 s: the bound follows the
	// host past the library's 2 x 30 s.
	e, err := New(WithChildEvaluation(func(context.Context) (EvaluationProcess, error) { return nil, nil },
		WithChildTimeLimit(90*time.Second)))
	if err != nil {
		t.Fatal(err)
	}

	if got := e.callTime(); got != 90*time.Second {
		t.Fatalf("callTime() = %s, want 1m30s", got)
	}

	// A limit that is not positive is refused.
	_, err = New(WithChildEvaluation(func(context.Context) (EvaluationProcess, error) { return nil, nil },
		WithChildTimeLimit(0)))
	if !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("err = %v, want ErrInvalidOption", err)
	}
}
