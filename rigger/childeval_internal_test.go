// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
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
