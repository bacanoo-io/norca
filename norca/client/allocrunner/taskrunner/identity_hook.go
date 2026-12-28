// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"

	log "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/helper/users"
)

// identityHook sets the task runner's Nomad workload identity token
// based on the signed identity stored on the Allocation

const (
	// wiTokenFile is the name of the file holding the workload identity token
	// inside the task's secret directory (the variable is NORCA_TOKEN).
	wiTokenFile = "norca_token"
)

type identityHook struct {
	tr       *TaskRunner
	logger   log.Logger
	taskName string
	lock     sync.Mutex

	// tokenPath is the path in which to read and write the token
	tokenPath string
}

func newIdentityHook(tr *TaskRunner, logger log.Logger) *identityHook {
	h := &identityHook{
		tr:       tr,
		taskName: tr.taskName,
	}
	h.logger = logger.Named(h.Name())
	return h
}

func (*identityHook) Name() string {
	return "identity"
}

func (h *identityHook) Prestart(ctx context.Context, req *interfaces.TaskPrestartRequest, resp *interfaces.TaskPrestartResponse) error {
	h.lock.Lock()
	defer h.lock.Unlock()
	h.tokenPath = filepath.Join(req.TaskDir.SecretsDir, wiTokenFile)

	return h.setToken()
}

// setToken adds the Nomad token to the task's environment and writes it to a
// file if requested by the jobsepc.
func (h *identityHook) setToken() error {
	// The alloc and the task change with an update of the allocation: they
	// are read under the task runner's locks.
	token := h.tr.Alloc().SignedIdentities[h.taskName]
	if token == "" {
		return nil
	}

	h.tr.setNomadToken(token)

	if id := h.tr.Task().Identity; id != nil && id.File {
		if err := h.writeToken(token); err != nil {
			return err
		}
	}

	return nil
}

// writeToken writes the given token to disk
func (h *identityHook) writeToken(token string) error {
	// Write token as owner readable only
	err := withTaskFile(h.tokenPath, func(dir *taskfs.Dir, name string) error {
		return users.WriteFileFor(h.logger, dir, name, []byte(token), h.tr.taskUser())
	})
	if err != nil {
		return fmt.Errorf("failed to write norca token: %w", err)
	}

	return nil
}
