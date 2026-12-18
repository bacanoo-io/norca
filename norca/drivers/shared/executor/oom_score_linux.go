// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package executor

import (
	"os"
	"path/filepath"
	"strconv"
)

// resetOOMScoreAdj gives the process the default OOM score adjustment, 0.
// A task started by the universal executor inherits the adjustment of the
// agent, which is often lowered so the OOM killer spares the agent; the task
// must not be spared with it. Raising the adjustment needs no privilege.
func resetOOMScoreAdj(pid int) error {
	return resetOOMScoreAdjAt("/proc", pid)
}

// resetOOMScoreAdjAt is resetOOMScoreAdj for the proc file system at
// procRoot.
func resetOOMScoreAdjAt(procRoot string, pid int) error {
	file := filepath.Join(procRoot, strconv.Itoa(pid), "oom_score_adj")
	return os.WriteFile(file, []byte("0"), 0)
}
