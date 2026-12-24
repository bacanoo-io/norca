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
