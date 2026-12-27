// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package logmon

import (
	"context"
	"path/filepath"

	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/drivers/shared/leftover"
)

// processName names the logmon process of a task in its command line, so that it is found
// without the saved address.
func processName(logDir, task string) string {
	return filepath.Join(logDir, task)
}

// StopLeftover ends the logmon process of a task that a former client started, when the address
// of that process is lost.
func StopLeftover(ctx context.Context, logger hclog.Logger, logDir, task string) error {
	name := processName(logDir, task)
	_, err := leftover.Search{Owner: func(args []string) bool {
		return len(args) == 3 && args[1] == "logmon" && args[2] == name
	}}.Stop(ctx, logger, 0, "")
	return err
}
