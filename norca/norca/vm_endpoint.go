// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
)

// VM endpoint serves the nodes that run VMs.
type VM struct {
	srv *Server
	ctx *RPCContext
}

func NewVMEndpoint(srv *Server, ctx *RPCContext) *VM {
	return &VM{srv: srv, ctx: ctx}
}

// ImageSource returns where a node loads the image of a task from. Only the node
// that has the allocation gets it, with its secret: the address can have a
// password in it. So the address is in no error, log or metric either.
//
// A client can end the task for good after a refusal. So only a leader that a
// quorum has confirmed answers, and nothing is refused before that: the state of
// another server can lack the node or the allocation that the client has already,
// or have a source that is closed by now. A new leader can be behind for a moment
// too, which MinIndex of the request tells. All refusals here are ones that a new
// try does not change.
//
// The code tells them apart: VMImageBlockedCode if an administrator has blocked the
// image, which a node obeys also if it has the image. VMImageNoSourceCode if the
// namespace has no right to the source, 404 if the source does not have the image of
// the job. A permission denied has no code and is for everything that the node itself
// may not ask.
func (v *VM) ImageSource(args *structs.VMImageSourceRequest, reply *structs.VMImageSourceResponse) error {
	// The identity is for the metric alone. This server can be behind, and
	// without ACLs there is no identity of a node.
	_ = v.srv.Authenticate(v.ctx, args)
	if err := v.srv.checkNodeRPCRegion(v.ctx, args); err != nil {
		return err
	}
	args.Consistent = true // also if the caller allows an old answer
	if done, err := v.srv.forward("VM.ImageSource", args, args, reply); done {
		return err
	}
	v.srv.MeasureRPCRate("vm", structs.RateMetricRead, args)
	defer metrics.MeasureSince([]string{"server", "vm", "image_source"}, time.Now())

	// A lookup of something that is no UUID is an error of the state.
	if !helper.IsUUID(args.AuthToken) || !helper.IsUUID(args.AllocID) {
		return structs.ErrPermissionDenied
	}
	snap, err := v.srv.State().Snapshot()
	if err != nil {
		return err
	}
	node, err := snap.NodeBySecretID(nil, args.AuthToken)
	if err != nil {
		return err
	}
	alloc, err := snap.AllocByID(nil, args.AllocID)
	if err != nil {
		return err
	}
	if node == nil || alloc == nil || alloc.NodeID != node.ID {
		if index, err := snap.LatestIndex(); err != nil {
			return err
		} else if index < args.MinIndex {
			return errors.New("the state of the servers is behind that of the node: ask again")
		}
		return structs.ErrPermissionDenied
	}

	task := alloc.LookupTask(args.Task)
	if task == nil || !isVMTask(task) {
		return fmt.Errorf("the allocation has no VM with this name: %w", structs.ErrPermissionDenied)
	}
	if vmTaskHasEnded(alloc, task) {
		return fmt.Errorf("the allocation has ended: %w", structs.ErrPermissionDenied)
	}

	// The job of the allocation is the version that it runs. Other faults of its
	// config do not matter here: it was checked when it was submitted.
	config, _ := structs.ParseVMTaskConfig(task.Config)
	if err := checkBlockedVMImage(snap, alloc.Namespace, config); err != nil {
		if blocked, ok := errors.AsType[*blockedVMImageError](err); ok {
			return structs.NewErrRPCCoded(structs.VMImageBlockedCode, blocked.Error())
		}
		return err
	}
	store, name, _ := structs.ParseVMImageName(config.Image) // both empty for a wrong name
	if store == "" || config.ImageDigest == "" {
		return structs.NewErrRPCCodedf(http.StatusNotFound,
			"the job of the allocation has no image with its source and its digest: submit the job again")
	}
	_, _, image, err := vmStoreImage(snap, alloc.Namespace, config.Image)
	if err != nil {
		return err
	}
	if image.Checksum != config.ImageDigest {
		return structs.NewErrRPCCodedf(http.StatusNotFound,
			"the source %q has another image with the name %q now: submit the job again to take it", store, name)
	}

	reply.Image = &structs.VMImageSource{Name: config.Image, Digest: image.Checksum, URL: image.URL, Format: image.Format}
	v.srv.setQueryMeta(&reply.QueryMeta)
	return nil
}

// vmTaskHasEnded returns whether the client starts the task no more.
//
// A task with the hook poststop starts when the others have ended: after the
// servers have stopped the allocation, and also when the client has reported it
// as failed, which it does as soon as one task has failed. It can also be on a
// node that was lost and is back. So its own state tells the end then.
func vmTaskHasEnded(alloc *structs.Allocation, task *structs.Task) bool {
	if !task.IsPoststop() {
		return alloc.TerminalStatus()
	}
	if !alloc.ClientTerminalStatus() {
		return false
	}
	state := alloc.TaskStates[task.Name]
	return alloc.ClientStatus == structs.AllocClientStatusComplete || state != nil && state.State == structs.TaskStateDead
}
