// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

var _ interfaces.TaskPrestartHook = (*networkPolicyHook)(nil)

// networkPolicyHook asks before each start of the task whether the network policies
// of the allocation hold (Config.NetworkPolicies). The rules themselves are the work
// of the hook of the allocation.
type networkPolicyHook struct {
	enforced func() error
	running  func() bool
}

func (*networkPolicyHook) Name() string { return "network_policy" }

// Prestart is never done: the next start asks again.
//
// After the end of ctx it returns nil without rules. That lets no task run without them: ctx
// ends only with a kill or a shutdown, and the task runner looks for both between the hooks
// and the start. An error would count as a failed start.
func (h *networkPolicyHook) Prestart(ctx context.Context, _ *interfaces.TaskPrestartRequest, _ *interfaces.TaskPrestartResponse) error {
	if h.running() {
		return nil // the client attaches to the task, which is no start
	}
	if ctx.Err() != nil {
		return nil
	}
	if err := h.enforced(); err != nil && ctx.Err() == nil {
		return structs.NewRecoverableError(err, true) // the restart policy tries again
	}
	return nil
}
