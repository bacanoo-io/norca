// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drivers

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// endedStream is a stream whose caller sends nothing more.
type endedStream struct{ err error }

func (s endedStream) Recv() (*ExecTaskStreamingRequestMsg, error) { return nil, s.err }
func (s endedStream) Send(*ExecTaskStreamingResponseMsg) error    { return nil }

// The end of the stream ends the input of the command, but not in a TTY session, whose output
// would end with it. An error ends both.
func TestStreamToExecOptions_EndOfInput(t *testing.T) {
	ci.Parallel(t)
	failed := errors.New("connection lost")
	for _, tc := range []struct {
		name      string
		tty       bool
		err, want error // want is what a read of the input returns, nil when it waits
	}{
		{"the end", false, io.EOF, io.EOF},
		{"an error", false, failed, failed},
		{"the end in a TTY session", true, io.EOF, nil},
		{"an error in a TTY session", true, failed, failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, _ := StreamToExecOptions(context.Background(), []string{"sh"}, tc.tty, endedStream{tc.err})
			defer opts.Stdout.Close()
			defer opts.Stderr.Close()
			read := make(chan error, 1)
			go func() {
				_, err := opts.Stdin.Read(make([]byte, 1))
				read <- err
			}()
			if tc.want != nil {
				select {
				case err := <-read:
					must.ErrorIs(t, err, tc.want)
				case <-time.After(5 * time.Second):
					t.Fatal("the input is still open")
				}
				return
			}
			select {
			case err := <-read:
				t.Fatalf("the input ended: %v", err)
			case <-time.After(200 * time.Millisecond):
			}
			must.NoError(t, opts.Stdin.Close()) // as the driver does
			must.ErrorIs(t, <-read, io.ErrClosedPipe)
		})
	}
}

// brokenStream is a stream whose caller is gone: nothing can be sent, and the
// end of the input is not noticed.
type brokenStream struct{ ctx context.Context }

func (s brokenStream) Recv() (*ExecTaskStreamingRequestMsg, error) {
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}
func (brokenStream) Send(*ExecTaskStreamingResponseMsg) error { return errors.New("broken pipe") }

// The driver's write of output returns with an error when nobody takes the
// output any more.
func TestStreamToExecOptions_OutputAfterSendError(t *testing.T) {
	ci.Parallel(t)
	opts, _ := StreamToExecOptions(t.Context(), []string{"yes"}, false, brokenStream{t.Context()})
	for name, w := range map[string]io.Writer{"stdout": opts.Stdout, "stderr": opts.Stderr} {
		done := make(chan error, 1)
		go func() {
			var err error
			for i := 0; i < 10 && err == nil; i++ {
				_, err = w.Write([]byte("y"))
			}
			done <- err
		}()
		select {
		case err := <-done:
			must.Error(t, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("the write to %s waits", name)
		}
	}
}

// silentStream is a stream that nothing arrives from, and that blocks what is
// sent to it.
type silentStream struct{ block chan struct{} }

func (s silentStream) Recv() (*ExecTaskStreamingRequestMsg, error) {
	<-s.block
	return nil, io.EOF
}
func (s silentStream) Send(*ExecTaskStreamingResponseMsg) error { <-s.block; return nil }

// The end of the context ends the reads and writes of the driver.
func TestStreamToExecOptions_EndOfContext(t *testing.T) {
	ci.Parallel(t)
	stream := silentStream{make(chan struct{})}
	defer close(stream.block)
	ctx, cancel := context.WithCancel(context.Background())
	opts, _ := StreamToExecOptions(ctx, []string{"sh"}, true, stream)

	done := make(chan error, 2)
	go func() {
		_, err := opts.Stdin.Read(make([]byte, 1))
		done <- err
	}()
	go func() {
		var err error
		for err == nil { // the first write is taken
			_, err = opts.Stdout.Write([]byte("y"))
		}
		done <- err
	}()
	cancel()
	for range 2 {
		select {
		case err := <-done:
			must.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Fatal("the driver still waits")
		}
	}
}
