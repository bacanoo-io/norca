// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// errStreamStopped is the cause of the end of a stream whose stop channel was
// closed.
var errStreamStopped = fmt.Errorf("the stream was stopped: %w", context.Canceled)

// streamFrames sends a request with open and passes on the frames of its answer.
// The stream ends with the answer, with the context of q, and when stop is
// closed, which end the request too.
//
// The channel of the frames is closed at the end. An error is in the error
// channel before that, so a reader that finds the frames closed can look for it;
// the end by stop has none. endError returns the error for one of decoding a
// frame, io.EOF at the end of the answer; nil for none. When the request fails,
// the channel of the frames is nil and the error is there at once.
func streamFrames(q *QueryOptions, stop <-chan struct{}, open func(q *QueryOptions) (io.ReadCloser, error),
	endError func(err error, dec *json.Decoder) error) (<-chan *StreamFrame, <-chan error) {

	errCh := make(chan error, 1)

	// The end of the context ends a read of the answer that waits for a frame.
	ctx, cancel := context.WithCancelCause(q.Context())
	go func() {
		select {
		case <-stop:
			cancel(errStreamStopped)
		case <-ctx.Done():
		}
	}()

	body, err := open(q.WithContext(ctx))
	if err != nil {
		cancel(nil)
		errCh <- err
		return nil, errCh
	}

	frames := make(chan *StreamFrame, 10)
	go func() {
		defer cancel(nil)
		defer body.Close()
		defer close(frames)

		dec := json.NewDecoder(body)
		for {
			var frame StreamFrame
			err := dec.Decode(&frame)
			if err != nil {
				err = endError(err, dec)
			} else if frame.IsHeartbeat() {
				continue
			} else {
				select {
				case frames <- &frame:
					continue
				case <-ctx.Done():
					err = context.Cause(ctx)
				}
			}
			if err != nil && !errors.Is(context.Cause(ctx), errStreamStopped) {
				errCh <- err
			}
			return
		}
	}()
	return frames, errCh
}
