// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drivers

import (
	"context"
	"errors"
	"io"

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

// The errors of a ConsoleOpener.
var (
	ErrNoConsole    = errors.New("only a VM has a console")
	ErrConsoleInUse = errors.New("the console is in use")
	ErrConsoleTaken = errors.New("another client has taken over the console")
)

// ConsoleOpener is a driver whose tasks have a console, at which a user can log in. It is no
// part of the protocol of external driver plugins.
type ConsoleOpener interface {
	// OpenConsole returns the console of a task that runs. ctx is for the opening only. One
	// client at a time has it. A second one gets ErrConsoleInUse, unless it takes over: then
	// the first one gets ErrConsoleTaken when it reads.
	//
	// Reading begins with the last output of before. A reader that is slow misses a part of
	// the output, and a line says so. It gets io.EOF when the VM has ended. Close ends each
	// call that waits. What was read or written must not get into an error or a log.
	//
	// The error is ErrNoConsole if the task cannot have a console, and ErrTaskNotFound if it
	// does not run.
	OpenConsole(ctx context.Context, taskID string, takeOver bool) (Console, error)
}

// Console is what one client has of the console of a VM.
type Console interface {
	io.ReadWriteCloser

	// Done is closed when nothing new comes any more, also if nobody reads. Err says why then,
	// with the error that Read returns after the last output.
	Done() <-chan struct{}
	Err() error
}

// StrayStopper is a driver whose tasks can outlive all that the client knows of them, such as
// VMs. The client asks it once after each of its starts, and has it stop those whose allocation
// is gone. It is no part of the protocol of external driver plugins.
type StrayStopper interface {
	// NodeVMs returns every VM of this node on the host, also one that does not run and one
	// that the client does not know. If the driver cannot see all of them, for example
	// because the host does not answer, it returns an error, and the client asks again. A
	// driver that is turned off returns none, and no error.
	NodeVMs(ctx context.Context) ([]NodeVM, error)

	// StopStray shuts the VM down and removes its definition. Its disks stay. It returns
	// when the VM is gone, or soon after ctx ends. It is no error if there is none.
	//
	// It stops only the start vm.StartID. If the task was started again in the meantime,
	// that VM goes on.
	//
	// why is for the log of the driver. The error goes into the log of the client, so it
	// holds nothing of what is in the VM.
	StopStray(ctx context.Context, vm NodeVM, why string) error
}

// NodeVM is a VM that a driver has on this host. The driver keeps all of it with the VM when it
// defines it, so that it is there after the client lost its state.
type NodeVM struct {
	AllocID, Task string
	StartID       string // TaskConfig.ID
	Cluster       string // TaskConfig.Cluster
}

// NetworkStatus is the network of an allocation as a driver finds it in the namespace of
// NetworkIsolationSpec.
type NetworkStatus struct {
	// Mode is the network mode of the group, for example "bridge" or "cni/lan". External
	// plugins do not get it, like the rest of NetworkStatus.
	Mode string

	// Interface is the one with the addresses.
	Interface string

	// Addresses have no prefix length. The first one is the address of the allocation. With
	// IPv4 and IPv6 there is one of each.
	Addresses []string
}
