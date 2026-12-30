// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"fmt"
	"os"

	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	hclog "github.com/hashicorp/go-hclog"
)

// cgroupsRequired reports whether the client must manage the cgroups of its
// tasks. An agent that runs as root outside dev mode does: it limits the
// tasks through them, so it does not start without them. A dev agent, and an
// agent run as a normal user (which cannot create cgroups), run without
// cpuset management when the setup fails, as before; so do test clients
// (CgroupsOptional).
func cgroupsRequired(cfg *config.Config) bool {
	return !cfg.DevMode && !cfg.CgroupsOptional && os.Geteuid() == 0
}

// newCpusetManager sets up the cgroup parent of the client and returns the
// manager of the cpusets of its tasks.
func newCpusetManager(cfg *config.Config, logger hclog.Logger) (cgutil.CpusetManager, error) {
	var host []uint16 // the cores of reserved.cores
	if cfg.Node != nil && cfg.Node.ReservedResources != nil {
		host = cfg.Node.ReservedResources.Cpu.ReservedCpuCores
	}
	if !cgroupsRequired(cfg) {
		return cgutil.CreateCPUSetManager(cfg.CgroupParent, cfg.ReservableCores, host, logger), nil
	}
	m, err := cgutil.InitCPUSetManager(cfg.CgroupParent, cfg.ReservableCores, host, logger)
	if err != nil {
		return nil, fmt.Errorf("client cannot run tasks without its cgroups: %w", err)
	}
	return m, nil
}

// weighRestored tells the weigher of the restored allocations before their runners run and before
// it looks: the VMs of the client before this one must not look like ended ones. The runners tell
// it again, and of the end.
//
// must be called while holding c.allocLock
func (c *Client) weighRestored() {
	for _, ar := range c.allocs {
		if !ar.AllocState().ClientTerminalStatus() {
			c.sliceWeigher.AddAlloc(ar.Alloc())
		}
	}
}

// weighSlices runs the weigher of the tasks and the VMs until the client shuts down.
func (c *Client) weighSlices() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-c.shutdownCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	c.sliceWeigher.Run(ctx)
}
