// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package pluginmanager

import (
	"context"
	"errors"
	"time"

	"github.com/bacanoo-io/norca/norca/helper"
)

const (
	// retryBase and retryLimit are the shortest and the longest wait before a stream of
	// a plugin is opened again.
	retryBase  = 5 * time.Second
	retryLimit = 2 * time.Minute
)

// ErrStreamEnded is the error of a stream that the plugin closed without a reason, as it
// does when its process ends.
var ErrStreamEnded = errors.New("the plugin ended the stream")

// Follow passes the values of a stream of a plugin to receive until ctx is done, and
// opens the stream again when it ends. Whatever goes wrong is handled the same way: that
// open fails, which starts the plugin when it does not run, that the stream ends, and
// that receive returns an error. Follow then calls failed, with the number of failures
// since the last value that was good, and waits. The wait grows with that number, so a
// plugin that ends right after each start is not started all the time. When failed
// returns false the stream is given up.
func Follow[T any](ctx context.Context, open func(context.Context) (<-chan T, error),
	receive func(T) error, failed func(err error, failures uint64) bool) {

	var failures uint64
	for {
		err := followOnce(ctx, open, func(value T) error {
			err := receive(value)
			if err == nil {
				failures = 0
			}
			return err
		})
		if ctx.Err() != nil {
			return
		}
		failures++
		if !failed(err, failures) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(helper.Backoff(retryBase, retryLimit, failures-1)):
		}
	}
}

func followOnce[T any](ctx context.Context, open func(context.Context) (<-chan T, error), receive func(T) error) error {
	// Ends the stream in the plugin when a value of it was not good
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	values, err := open(ctx)
	if err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case value, ok := <-values:
			if !ok {
				return ErrStreamEnded
			}
			if err := receive(value); err != nil {
				return err
			}
		}
	}
}
