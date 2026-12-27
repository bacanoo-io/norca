// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package csi

import (
	"context"
	"path"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// maxTries is how often a call goes to the plugin at most.
	maxTries = 3

	// tryTimeout is how long the plugin has for one try. A plugin may need long for a
	// good reason, and one that was interrupted may refuse the next try because it still
	// works on the first. The context of the caller limits all tries together.
	tryTimeout = 2 * time.Minute

	// retryWait is the wait before the second try, and the third waits three times as
	// long: a plugin that is started again needs some seconds, and gRPC connects to it
	// once a second at first.
	retryWait = time.Second
)

// repeatable are the calls that are tried again. The CSI specification requires of a plugin
// that a call that changes something can be repeated with the same arguments: volumes and
// snapshots are created under a name that stays the same. The others only read. The calls of
// the health check and of the fingerprint are missing here, because they come again anyway.
var repeatable = map[string]bool{
	"CreateVolume":               true,
	"DeleteVolume":               true,
	"ControllerPublishVolume":    true,
	"ControllerUnpublishVolume":  true,
	"ValidateVolumeCapabilities": true,
	"ListVolumes":                true,
	"GetCapacity":                true,
	"ControllerGetVolume":        true,
	"CreateSnapshot":             true,
	"DeleteSnapshot":             true,
	"ListSnapshots":              true,
	"ControllerExpandVolume":     true,
	"NodeStageVolume":            true,
	"NodeUnstageVolume":          true,
	"NodePublishVolume":          true,
	"NodeUnpublishVolume":        true,
	"NodeExpandVolume":           true,
}

// retryInterceptor repeats a call that the plugin could not take (Unavailable), or that it did
// not answer within tryTimeout. Every other error is an answer, and stays.
func retryInterceptor(tryTimeout, retryWait time.Duration) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if !repeatable[path.Base(method)] {
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		wait := retryWait
		for try := 1; ; try++ {
			tryCtx, cancel := context.WithTimeout(ctx, tryTimeout)
			err := invoker(tryCtx, method, req, reply, cc, opts...)
			timedOut := tryCtx.Err() != nil
			cancel()
			if err == nil || ctx.Err() != nil || try == maxTries ||
				!timedOut && status.Code(err) != codes.Unavailable {
				return err
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return err
			case <-timer.C:
			}
			wait *= 3
		}
	}
}
