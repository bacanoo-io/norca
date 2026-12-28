// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drivers

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers/proto"
	"github.com/shoenig/test/must"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
)

// failingDriver is a driver that starts no task.
type failingDriver struct {
	DriverPlugin
	err error
}

func (d failingDriver) StartTask(*TaskConfig) (*TaskHandle, *DriverNetwork, error) {
	return nil, nil, d.err
}

// startClient hands the request of the client to the server, as gRPC does.
type startClient struct {
	proto.DriverClient
	server *driverPluginServer
}

func (c startClient) StartTask(ctx context.Context, req *proto.StartTaskRequest, _ ...grpc.CallOption) (*proto.StartTaskResponse, error) {
	resp, err := c.server.StartTask(ctx, req)
	// only the status goes over the wire
	return resp, status.Convert(err).Err()
}

// Whether a task can be started again is known to the client too when the driver
// says more about the error.
func TestStartTask_RecoverableErrorTravels(t *testing.T) {
	ci.Parallel(t)

	cause := errors.New("no route to the registry")
	for name, tc := range map[string]struct {
		err         error
		recoverable bool
	}{
		"recoverable":         {structs.NewRecoverableError(cause, true), true},
		"wrapped recoverable": {fmt.Errorf("failed to pull: %w", structs.NewRecoverableError(cause, true)), true},
		"wrapped final":       {fmt.Errorf("failed to pull: %w", structs.NewRecoverableError(cause, false)), false},
		"other":               {cause, false},
	} {
		t.Run(name, func(t *testing.T) {
			server := &driverPluginServer{impl: failingDriver{err: tc.err}}
			client := &driverPluginClient{client: startClient{server: server}, doneCtx: context.Background()}
			_, _, err := client.StartTask(&TaskConfig{ID: "a", Resources: &Resources{}})
			must.Error(t, err)
			must.Eq(t, tc.recoverable, structs.IsRecoverable(err))
			must.StrContains(t, err.Error(), tc.err.Error())
		})
	}
}
