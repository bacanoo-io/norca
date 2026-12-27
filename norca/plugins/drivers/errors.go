// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drivers

import (
	"context"
	"errors"
	"fmt"

	"github.com/bacanoo-io/norca/norca/helper/pluginutils/grpcutils"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var ErrTaskNotFound = fmt.Errorf("task not found for given id")

var DriverRequiresRootMessage = "Driver must run as root"

var NoCgroupMountMessage = "Failed to discover cgroup mount point"

var CgroupMountEmpty = "Cgroup mount point unavailable"

// taskErrToGrpc returns the error of a call for a task as a plugin sends it.
// ErrTaskNotFound gets a status by which taskErrFromGrpc knows it.
func taskErrToGrpc(err error) error {
	if errors.Is(err, ErrTaskNotFound) {
		return status.Error(codes.NotFound, ErrTaskNotFound.Error())
	}
	return err
}

// taskErrFromGrpc returns the error of a call to a plugin for a task. The text
// is compared too, as a driver may send a NotFound of what it works with.
func taskErrFromGrpc(err error, pluginCtx context.Context) error {
	if s, ok := status.FromError(err); ok && s.Code() == codes.NotFound && s.Message() == ErrTaskNotFound.Error() {
		return ErrTaskNotFound
	}
	return grpcutils.HandleGrpcErr(err, pluginCtx)
}
