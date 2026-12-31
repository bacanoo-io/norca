// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drivers

import (
	"context"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// ImagePreparer is a driver that loads the image of a task before the start. Loading can
// take minutes, and StartTask can neither be cancelled nor tell how far it is. It is no part
// of the protocol of external driver plugins.
type ImagePreparer interface {
	// PrepareImage loads the image of the task if the host does not have it. The client
	// calls it before each start, but not when it attaches to a task that runs. It returns
	// soon after ctx ends: the client waits for it when the task is killed.
	//
	// The image stays on the host for at least 10 minutes then, also if no task uses it: the
	// client can ask the servers once more before it starts the task. If that takes too long,
	// it calls PrepareImage again.
	//
	// After an error the restart policy of the task decides, unless the error says that a
	// new try cannot help (structs.NewRecoverableError with false). So an error of Source is
	// passed on with %w.
	PrepareImage(ctx context.Context, r *ImageRequest) error
}

// ImageRequest is the request for the image of a task.
type ImageRequest struct {
	AllocID, Task string

	// Config is that of the task in the job. Its variables are not replaced, and the driver
	// must not change it.
	Config map[string]any

	// Source returns where the image is. The client has asked the servers for it before it
	// called PrepareImage, so it returns at once. It has an error if they do not give the
	// address of this image any more: a driver that has the image starts the task all the
	// same, so it calls Source only to load. It can be called at any time and by many
	// callers at once, also after PrepareImage returned.
	//
	// The address in the answer can hold a password. It must not get into an error, a
	// progress text or a log.
	Source func(ctx context.Context) (*structs.VMImageSource, error)

	// Progress takes a short text for the user, for example how much is loaded. The client
	// makes events of them, but not of each one if they come fast. The last one always
	// becomes an event. It can be called by many callers at once, and does nothing after
	// PrepareImage returned.
	Progress func(text string)
}

// ReadinessReporter is a driver whose tasks can run long before they are of use, such as a
// VM that boots. The allocation gets healthy only when each of them is ready. A driver that is
// none has tasks that are ready when they run. It is no part of the protocol of external
// driver plugins.
type ReadinessReporter interface {
	// TaskReady returns if the task is ready. The client asks every half second until the
	// first yes, and for an allocation that runs already also after an update of its job or
	// a restart of the client. So a task that was ready once stays so, also after RecoverTask
	// and when nothing in it answers any more.
	//
	// It returns what the driver knows and does not wait for the guest. While it does, the
	// task is not ready, and after an update of the job the client can ask again before the
	// first call has returned.
	//
	// The error is why the task is not ready or why the driver does not know. It is no end of
	// the task. If the time for a deployment runs out, the user reads it in an event, so it is
	// short and holds nothing secret.
	TaskReady(taskID string) (bool, error)
}

// NetworkStatus is the network of an allocation as a driver finds it in the namespace of
// NetworkIsolationSpec.
type NetworkStatus struct {
	// Interface is the one with the addresses.
	Interface string

	// Addresses have no prefix length. The first one is the address of the allocation. With
	// IPv4 and IPv6 there is one of each.
	Addresses []string
}
