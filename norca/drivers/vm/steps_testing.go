// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !release

package vm

import (
	"context"
	"os"
)

// waitAtVar names the step of a start where the driver waits until the agent ends. A test
// kills the agent there, and looks at what the next one makes of it.
const waitAtVar = "NORCA_VM_WAIT_AT"

func waitAt(ctx context.Context, step string) error {
	if os.Getenv(waitAtVar) != step {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}
