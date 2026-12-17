// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package mtlsproxy

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/client/discovery"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
)

// IntentionWatcherConfig configures an IntentionWatcher.
type IntentionWatcherConfig struct {
	Logger hclog.Logger

	// RPC reaches the servers.
	RPC discovery.RPCFunc

	// NodeSecret authenticates the intention reads in the local region.
	NodeSecret func() string

	// Region and Namespace select the intentions.
	Region    string
	Namespace string

	// OnChange is called after the intentions changed, and after the first
	// read. It must not block.
	OnChange func()
}

// IntentionWatcher follows the service intentions of a namespace with
// blocking queries; the sidecar runner and the RBAC file writer share it.
type IntentionWatcher struct {
	cfg   IntentionWatcherConfig
	ready chan struct{}

	lock       sync.Mutex
	index      uint64
	intentions []*structs.ServiceIntention
	loaded     bool
}

// NewIntentionWatcher returns a watcher; Run runs it.
func NewIntentionWatcher(cfg IntentionWatcherConfig) *IntentionWatcher {
	if cfg.OnChange == nil {
		cfg.OnChange = func() {}
	}
	return &IntentionWatcher{cfg: cfg, ready: make(chan struct{})}
}

// Ready is closed after the first successful read.
func (w *IntentionWatcher) Ready() <-chan struct{} {
	return w.ready
}

// Intentions returns the intentions of the namespace, and whether they were
// read at least once. Without a read, no intention is known: the caller
// denies every connection.
func (w *IntentionWatcher) Intentions() ([]*structs.ServiceIntention, bool) {
	w.lock.Lock()
	defer w.lock.Unlock()
	return slices.Clone(w.intentions), w.loaded
}

// Run follows the intentions until ctx ends. A blocking query in progress
// when ctx ends is not interrupted: Run returns after it.
func (w *IntentionWatcher) Run(ctx context.Context) {
	backoff := retryMin
	for ctx.Err() == nil {
		w.lock.Lock()
		index := w.index
		w.lock.Unlock()

		args := &structs.ServiceIntentionListRequest{QueryOptions: structs.QueryOptions{
			Region:        w.cfg.Region,
			Namespace:     w.cfg.Namespace,
			AuthToken:     w.cfg.NodeSecret(),
			AllowStale:    true,
			MinQueryIndex: index,
			MaxQueryTime:  blockingWait,
		}}
		var reply structs.ServiceIntentionListResponse
		if err := w.cfg.RPC("ServiceIntention.List", args, &reply); err != nil {
			if ctx.Err() != nil {
				return
			}
			w.cfg.Logger.Debug("failed to read the service intentions", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(2*backoff, retryMax)
			continue
		}
		backoff = retryMin

		w.lock.Lock()
		first := !w.loaded
		changed := reply.Index != w.index || first
		if reply.Index < w.index {
			// the servers were restored to an older state
			w.index = 0
		} else {
			w.index = reply.Index
		}
		w.intentions = reply.Intentions
		w.loaded = true
		w.lock.Unlock()
		if first {
			close(w.ready)
		}
		if changed {
			w.cfg.OnChange()
		}
	}
}
