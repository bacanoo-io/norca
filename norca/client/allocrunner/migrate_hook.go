// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"errors"
	"fmt"

	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	log "github.com/hashicorp/go-hclog"
)

// migratePather is a migrator that copies the data of a previous allocation
// from another node, by one of several paths. It is checked on the migrator
// of the hook, so that config.PrevAllocMigrator stays as it is for the others.
type migratePather interface {
	// LastMigratePath returns the path of the last attempt of the
	// migration ("direct" or "relay"), or "" before one.
	LastMigratePath() string
}

// diskMigrationHook migrates ephemeral disk volumes. Depends on alloc dir
// being built but must be run before anything else manipulates the alloc dir.
type diskMigrationHook struct {
	// ctx ends when the allocation is stopped or destroyed, or the runner
	// shuts down; the wait for the previous allocation and the migration
	// end with it.
	ctx          context.Context
	allocDir     *allocdir.AllocDir
	allocWatcher config.PrevAllocMigrator
	events       taskEventEmitter
	logger       log.Logger
}

func newDiskMigrationHook(ctx context.Context, logger log.Logger, allocWatcher config.PrevAllocMigrator, allocDir *allocdir.AllocDir, events taskEventEmitter) *diskMigrationHook {
	h := &diskMigrationHook{
		ctx:          ctx,
		allocDir:     allocDir,
		allocWatcher: allocWatcher,
		events:       events,
	}
	h.logger = logger.Named(h.Name())
	return h
}

func (h *diskMigrationHook) Name() string {
	return "migrate_disk"
}

func (h *diskMigrationHook) Prerun() error {
	ctx := h.ctx

	// Wait for a previous alloc - if any - to terminate
	if err := h.allocWatcher.Wait(ctx); err != nil {
		return err
	}

	// Wait for data to be migrated from a previous alloc if applicable
	if err := h.allocWatcher.Migrate(ctx, h.allocDir); err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}

		// Soft-fail on migration errors: the tasks start without the
		// data, and an event of every task says why.
		h.logger.Warn("error migrating data from previous alloc", "error", err)
		h.events.EmitTaskEvents(structs.NewTaskEvent(structs.TaskPreviousDataNotMigrated).
			SetMessage(h.notMigratedMessage(err)))

		// Recreate alloc dir to ensure a clean slate
		h.allocDir.Destroy()
		if err := h.allocDir.Build(); err != nil {
			return fmt.Errorf("failed to clean task directories after failed migration: %v", err)
		}
	}

	return nil
}

// notMigratedMessage is the message of the task event of a migration that
// failed with err: the reason, and the path of the last attempt when the
// migrator names one.
func (h *diskMigrationHook) notMigratedMessage(err error) string {
	msg := err.Error()
	if pather, ok := h.allocWatcher.(migratePather); ok {
		if path := pather.LastMigratePath(); path != "" {
			msg += " (path: " + path + ")"
		}
	}
	return msg
}
