// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocwatcher

import (
	"archive/tar"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/tlsutil"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	nconfig "github.com/bacanoo-io/norca/norca/norca/structs/config"
	hclog "github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/hashicorp/go-msgpack/codec"
)

const (
	// getRemoteRetryIntv is minimum interval on which we retry
	// to fetch remote objects. We pick a value between this and 2x this.
	getRemoteRetryIntv = 30 * time.Second

	// migrateAttempts bounds the attempts of a migration of the data of a
	// previous allocation on another node (see migrateErrRetryable). In
	// direct mode the busy answers of the old node do not count against
	// it; migrateBusyBudget bounds them.
	migrateAttempts = 5

	// migrateRetryWait is the wait before the second attempt of a
	// migration; it doubles for every further one, up to
	// migrateRetryMaxWait. With five attempts a migration gives up about a
	// minute after the first failure, plus the time the attempts took.
	migrateRetryWait    = 5 * time.Second
	migrateRetryMaxWait = 30 * time.Second

	// migrateBusyBudget bounds, in direct mode, how long a migration asks a
	// busy old node again, counted from its first attempt. Busy is what
	// only a live listener of the direct path answers: 503 after it held
	// the request for a free transfer (about cstructs.AllocDirectSlotWait),
	// or a connection it accepted and closed in the TLS handshake (its
	// connection caps). Busy answers do not count against migrateAttempts,
	// so that a drain of a node with many large allocations does not lose
	// their data while the old node sends them in turn; the new allocation
	// waits to start meanwhile. Once the budget is spent, a busy answer
	// ends the migration as spent attempts do. The pause between two busy
	// attempts is the backoff of migrateRetryWait less the time the
	// attempt took (the listener's wait counts), at least a fifth of
	// migrateRetryWait, with up to a quarter more of jitter. Auto mode
	// takes the relay on a busy answer instead.
	migrateBusyBudget = 15 * time.Minute

	// migrateIdleTimeout ends an attempt of a migration whose stream brings
	// nothing for that long: a node that hangs must not hold the
	// allocation for good. It is at least twice the wait of the direct
	// listener for a free transfer (cstructs.AllocDirectSlotWait), so that
	// its answer after the wait still comes in time.
	migrateIdleTimeout = 2 * time.Minute

	// migrateDirectDialTimeout bounds the connect and the TLS handshake of
	// an attempt on the direct path together. In auto mode a direct path
	// that is not open by then gives way to the relay.
	migrateDirectDialTimeout = 5 * time.Second
)

// The paths of a migration, the values of the metric label path.
const (
	// migratePathDirect is the copy straight from the node of the previous
	// allocation, inside its datacenter.
	migratePathDirect = "direct"

	// migratePathRelay is the copy through the servers.
	migratePathRelay = "relay"
)

// RPCer is the interface needed by a prevAllocWatcher to make RPC calls.
type RPCer interface {
	// RPC allows retrieving remote allocs.
	RPC(method string, args interface{}, reply interface{}) error

	// RemoteStreamingRpcHandler opens a streaming RPC to a server; the
	// data of a previous allocation on another node comes through it.
	RemoteStreamingRpcHandler(method string) (structs.StreamingRpcHandler, error)
}

// terminated is the interface needed by a prevAllocWatcher to check if an
// alloc is terminated.
type terminated interface {
	Terminated() bool
}

// AllocRunnerMeta provides metadata about an AllocRunner such as its alloc and
// alloc dir.
type AllocRunnerMeta interface {
	GetAllocDir() *allocdir.AllocDir
	Listener() *cstructs.AllocListener
	Alloc() *structs.Allocation

	// EndedCh is closed when all tasks of the allocation have ended on this node.
	EndedCh() <-chan struct{}
}

type Config struct {
	// Alloc is the current allocation which may need to block on its
	// previous allocation stopping.
	Alloc *structs.Allocation

	// PreviousRunner is non-nil if Alloc has a PreviousAllocation and it is
	// running locally.
	PreviousRunner AllocRunnerMeta

	// PreemptedRunners is non-nil if Alloc has one or more PreemptedAllocations.
	PreemptedRunners map[string]AllocRunnerMeta

	// RPC allows the alloc watcher to monitor remote allocations.
	RPC RPCer

	// Config is necessary for using the RPC.
	Config *config.Config

	// MigrateToken is used to migrate remote alloc dirs when ACLs are
	// enabled.
	MigrateToken string

	// DirectMigrate is what the servers named of the direct path to the
	// data of the previous allocation
	// (NodeClientAllocsResponse.DirectMigrates), or nil.
	DirectMigrate *structs.DirectMigrate

	Logger hclog.Logger
}

// migratorLogger is the logger of the migrator of the allocation allocID,
// whose previous allocation is prevAllocID: every line names both.
func migratorLogger(base hclog.Logger, allocID, prevAllocID string) hclog.Logger {
	return base.Named("alloc_migrator").With("alloc_id", allocID).With("previous_alloc_id", prevAllocID)
}

func newMigratorForAlloc(c Config, tg *structs.TaskGroup, watchedAllocID string, m AllocRunnerMeta) config.PrevAllocMigrator {
	logger := migratorLogger(c.Logger, c.Alloc.ID, watchedAllocID)

	tasks := tg.Tasks
	migrate := tg.EphemeralDisk != nil && tg.EphemeralDisk.Migrate
	sticky := tg.EphemeralDisk != nil && (tg.EphemeralDisk.Sticky || migrate)
	var ids *dynamic.IDs
	if c.Config != nil {
		ids = c.Config.DynamicIDs
	}

	if m != nil {
		// Local Allocation because there's an alloc runner
		return &localPrevAlloc{
			allocID:      c.Alloc.ID,
			prevAllocID:  watchedAllocID,
			tasks:        tasks,
			sticky:       sticky,
			prevAllocDir: m.GetAllocDir(),
			prevListener: m.Listener(),
			prevStatus:   m.Alloc(),
			prevEnded:    m.EndedCh(),
			ids:          ids,
			logger:       logger,
		}
	}

	mode := config.AllocMigrateAuto
	if c.Config != nil && c.Config.AllocMigrate != nil && c.Config.AllocMigrate.Mode != "" {
		mode = c.Config.AllocMigrate.Mode
	}

	return &remotePrevAlloc{
		allocID:      c.Alloc.ID,
		prevAllocID:  watchedAllocID,
		tasks:        tasks,
		config:       c.Config,
		ids:          ids,
		migrate:      migrate,
		rpc:          c.RPC,
		migrateToken: c.MigrateToken,
		direct:       c.DirectMigrate,
		mode:         mode,
		logger:       logger,
		metricLabels: []metrics.Label{
			{Name: "alloc_id", Value: c.Alloc.ID},
			{Name: "namespace", Value: c.Alloc.Namespace},
			{Name: "job", Value: c.Alloc.JobID},
			{Name: "task_group", Value: c.Alloc.TaskGroup},
		},
	}
}

// newWatcherForAlloc uses a local or rpc-based watcher depending on whether
// AllocRunnerMeta is nil or not.
//
// Note that c.Alloc.PreviousAllocation must NOT be used in this func as it
// used for preemption which has a distinct field. The caller is responsible
// for passing the allocation to be watched as watchedAllocID.
func newWatcherForAlloc(c Config, watchedAllocID string, m AllocRunnerMeta) config.PrevAllocWatcher {
	logger := c.Logger.Named("alloc_watcher").With("alloc_id", c.Alloc.ID).With("previous_alloc_id", watchedAllocID)

	if m != nil {
		// Local Allocation because there's an alloc runner
		return &localPrevAlloc{
			allocID:      c.Alloc.ID,
			prevAllocID:  watchedAllocID,
			prevAllocDir: m.GetAllocDir(),
			prevListener: m.Listener(),
			prevStatus:   m.Alloc(),
			logger:       logger,
		}
	}

	return &remotePrevAlloc{
		allocID:      c.Alloc.ID,
		prevAllocID:  watchedAllocID,
		config:       c.Config,
		rpc:          c.RPC,
		migrateToken: c.MigrateToken,
		logger:       logger,
	}
}

// NewAllocWatcher creates a PrevAllocWatcher if either PreviousAllocation or
// PreemptedRunners are set. If any of the allocs to watch have local runners,
// wait for them to terminate directly.
// For allocs which are either running on another node or have already
// terminated their alloc runners, use a remote backend which watches the alloc
// status via rpc.
func NewAllocWatcher(c Config) (config.PrevAllocWatcher, config.PrevAllocMigrator) {
	if c.Alloc.PreviousAllocation == "" && c.PreemptedRunners == nil {
		return NoopPrevAlloc{}, NoopPrevAlloc{}
	}

	var prevAllocWatchers []config.PrevAllocWatcher
	var prevAllocMigrator config.PrevAllocMigrator = NoopPrevAlloc{}

	// We have a previous allocation, add its listener to the watchers, and
	// use a migrator.
	if c.Alloc.PreviousAllocation != "" {
		tg := c.Alloc.Job.LookupTaskGroup(c.Alloc.TaskGroup)
		m := newMigratorForAlloc(c, tg, c.Alloc.PreviousAllocation, c.PreviousRunner)
		prevAllocWatchers = append(prevAllocWatchers, m)
		prevAllocMigrator = m
	}

	// We are preempting allocations, add their listeners to the watchers.
	if c.PreemptedRunners != nil {
		for aid, r := range c.PreemptedRunners {
			w := newWatcherForAlloc(c, aid, r)
			prevAllocWatchers = append(prevAllocWatchers, w)
		}
	}

	groupWatcher := &groupPrevAllocWatcher{
		prevAllocs: prevAllocWatchers,
	}

	return groupWatcher, prevAllocMigrator
}

// localPrevAlloc is a prevAllocWatcher for previous allocations on the same
// node as an updated allocation.
type localPrevAlloc struct {
	// allocID is the ID of the alloc being blocked
	allocID string

	// prevAllocID is the ID of the alloc being replaced
	prevAllocID string

	// tasks on the new alloc
	tasks []*structs.Task

	// sticky is true if data should be moved
	sticky bool

	// prevAllocDir is the alloc dir for the previous alloc
	prevAllocDir *allocdir.AllocDir

	// prevListener allows blocking for updates to the previous alloc
	prevListener *cstructs.AllocListener

	// prevStatus allows checking if the previous alloc has already
	// terminated (and therefore won't send updates to the listener)
	prevStatus terminated

	// prevEnded is closed when the tasks of the previous alloc have ended. With sticky the
	// status is not enough: the servers may have set it, and a poststop task may still run.
	prevEnded <-chan struct{}

	// ids are the dynamic users, which go with the data
	ids *dynamic.IDs

	// waiting and migrating are true when alloc runner is waiting on the
	// prevAllocWatcher. Writers must acquire the waitingLock and readers
	// should use the helper methods IsWaiting and IsMigrating.
	waiting     bool
	migrating   bool
	waitingLock sync.RWMutex

	logger hclog.Logger
}

// IsWaiting returns true if there's a concurrent call inside Wait
func (p *localPrevAlloc) IsWaiting() bool {
	p.waitingLock.RLock()
	b := p.waiting
	p.waitingLock.RUnlock()
	return b
}

// IsMigrating returns true if there's a concurrent call inside Migrate
func (p *localPrevAlloc) IsMigrating() bool {
	p.waitingLock.RLock()
	b := p.migrating
	p.waitingLock.RUnlock()
	return b
}

// Wait on a local alloc to become terminal, exit, or the context to be done. When its data is
// moved, wait until its tasks have ended.
func (p *localPrevAlloc) Wait(ctx context.Context) error {
	p.waitingLock.Lock()
	p.waiting = true
	p.waitingLock.Unlock()
	defer func() {
		p.waitingLock.Lock()
		p.waiting = false
		p.waitingLock.Unlock()
	}()

	defer p.prevListener.Close()

	if p.sticky {
		p.logger.Debug("waiting for the tasks of the previous alloc to end")
		select {
		case <-p.prevEnded:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Don't bother blocking for updates from the previous alloc if it has
	// already terminated.
	if p.prevStatus.Terminated() {
		p.logger.Trace("previous allocation already terminated")
		return nil
	}

	// Block until previous alloc exits
	p.logger.Debug("waiting for previous alloc to terminate")
	for {
		select {
		case prevAlloc, ok := <-p.prevListener.Ch():
			if !ok || prevAlloc.Terminated() {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Migrate from previous local alloc dir to destination alloc dir.
func (p *localPrevAlloc) Migrate(ctx context.Context, dest *allocdir.AllocDir) error {
	if !p.sticky {
		// Not a sticky volume, nothing to migrate
		return nil
	}

	p.waitingLock.Lock()
	p.migrating = true
	p.waitingLock.Unlock()
	defer func() {
		p.waitingLock.Lock()
		p.migrating = false
		p.waitingLock.Unlock()
	}()

	p.logger.Debug("copying previous alloc")

	// The IDs are first: files of another allocation never belong to one that this does not have
	if err := p.ids.Take(p.prevAllocID, p.allocID); err != nil {
		return err
	}
	return dest.Move(p.prevAllocDir, p.tasks)
}

// remotePrevAlloc is a prevAllocWatcher for previous allocations on remote
// nodes as an updated allocation.
type remotePrevAlloc struct {
	// allocID is the ID of the alloc being blocked
	allocID string

	// prevAllocID is the ID of the alloc being replaced
	prevAllocID string

	// tasks on the new alloc
	tasks []*structs.Task

	// config for the Client to get AllocDir, Region, and Node.SecretID
	config *config.Config

	// ids are the dynamic users of this node
	ids *dynamic.IDs

	// prevTasks are the tasks of the group of the previous alloc, by their names. Set by Wait()
	prevTasks []string

	// migrate is true if data should be moved between nodes
	migrate bool

	// rpc provides an RPC method for watching for updates to the previous
	// alloc and determining what node it was on.
	rpc RPCer

	// nodeID is the node the previous alloc. Set by Wait() for use in
	// Migrate() iff the previous alloc has not already been GC'd.
	nodeID string

	// waiting and migrating are true when alloc runner is waiting on the
	// prevAllocWatcher. Writers must acquire the waitingLock and readers
	// should use the helper methods IsWaiting and IsMigrating.
	waiting     bool
	migrating   bool
	waitingLock sync.RWMutex

	logger hclog.Logger

	// migrateToken allows a client to migrate data in an ACL-protected remote
	// volume
	migrateToken string

	// metricLabels label the migrate metrics with the new allocation.
	metricLabels []metrics.Label

	// direct is what the servers named of the direct path to the data of
	// the previous allocation, or nil.
	direct *structs.DirectMigrate

	// mode is the alloc_migrate mode of this node: config.AllocMigrateAuto,
	// AllocMigrateDirect or AllocMigrateRelay.
	mode string

	// relayOnly is set when the migration takes the relay for every
	// attempt that is left: the mode or the path table chose it, or in
	// auto mode a direct connection could not be made or the old node
	// answered busy, forbidden or not found (fetch). Only the goroutine in
	// Migrate uses it.
	relayOnly bool

	// path is the path of the last attempt of the migration, or of the
	// first one before it is made (migratePathDirect or migratePathRelay);
	// "" before Migrate. It is guarded by waitingLock.
	path string

	// retryWait, idleTimeout, dialTimeout and busyBudget replace
	// migrateRetryWait, migrateIdleTimeout, migrateDirectDialTimeout and
	// migrateBusyBudget when set (tests).
	retryWait   time.Duration
	idleTimeout time.Duration
	dialTimeout time.Duration
	busyBudget  time.Duration
}

// lastPath returns the path of the last attempt of the migration:
// migratePathDirect or migratePathRelay. A migration that ended before its
// first attempt reports the path the attempt would have taken; it is "" when
// no migration started.
func (p *remotePrevAlloc) lastPath() string {
	p.waitingLock.RLock()
	defer p.waitingLock.RUnlock()
	return p.path
}

// LastMigratePath returns lastPath, for the task event of a migration that
// failed.
func (p *remotePrevAlloc) LastMigratePath() string {
	return p.lastPath()
}

func (p *remotePrevAlloc) setPath(path string) {
	p.waitingLock.Lock()
	defer p.waitingLock.Unlock()
	p.path = path
}

// IsWaiting returns true if there's a concurrent call inside Wait
func (p *remotePrevAlloc) IsWaiting() bool {
	p.waitingLock.RLock()
	b := p.waiting
	p.waitingLock.RUnlock()
	return b
}

// IsMigrating returns true if there's a concurrent call inside Migrate
func (p *remotePrevAlloc) IsMigrating() bool {
	p.waitingLock.RLock()
	b := p.migrating
	p.waitingLock.RUnlock()
	return b
}

// remoteErrFinal reports whether the error of a server is an answer that
// asking again does not change: the request was refused (permission, token,
// a method the server lacks, a coded 4xx error). The watcher retried those
// without end, and the allocation waited for good.
func remoteErrFinal(err error) bool {
	if err == nil {
		return false
	}
	if code, _, ok := structs.CodeFromRPCCodedErr(err); ok {
		return code >= 400 && code < 500
	}
	return structs.IsErrPermissionDenied(err) ||
		structs.IsErrTokenNotFound(err) ||
		structs.IsErrUnknownMethod(err)
}

// Wait until the remote previous allocation has terminated.
func (p *remotePrevAlloc) Wait(ctx context.Context) error {
	p.waitingLock.Lock()
	p.waiting = true
	p.waitingLock.Unlock()
	defer func() {
		p.waitingLock.Lock()
		p.waiting = false
		p.waitingLock.Unlock()
	}()

	p.logger.Debug("waiting for remote previous alloc to terminate")
	req := structs.AllocSpecificRequest{
		AllocID: p.prevAllocID,
		QueryOptions: structs.QueryOptions{
			Region:    p.config.Region,
			AuthToken: p.config.Node.SecretID,

			// Initially get response from leader, then switch to stale
			AllowStale: false,
		},
	}

	done := func() bool {
		select {
		case <-ctx.Done():
			return true
		default:
			return false
		}
	}

	for !done() {
		resp := structs.SingleAllocResponse{}
		err := p.rpc.RPC("Alloc.GetAlloc", &req, &resp)
		if remoteErrFinal(err) {
			return fmt.Errorf("failed to query previous alloc %s: %w", p.prevAllocID, err)
		}
		if err != nil {
			retry := getRemoteRetryIntv + helper.RandomStagger(getRemoteRetryIntv)
			timer, stop := helper.NewSafeTimer(retry)
			p.logger.Error("error querying previous alloc", "error", err, "wait", retry)
			select {
			case <-timer.C:
				continue
			case <-ctx.Done():
				stop()
				return ctx.Err()
			}
		}

		// Ensure that we didn't receive a stale response
		if req.AllowStale && resp.Index < req.MinQueryIndex {
			retry := getRemoteRetryIntv + helper.RandomStagger(getRemoteRetryIntv)
			timer, stop := helper.NewSafeTimer(retry)
			p.logger.Warn("received stale alloc; retrying",
				"req_index", req.MinQueryIndex,
				"resp_index", resp.Index,
				"wait", retry,
			)
			select {
			case <-timer.C:
				continue
			case <-ctx.Done():
				stop()
				return ctx.Err()
			}
		}

		if resp.Alloc == nil {
			p.logger.Debug("blocking alloc was GC'd")
			return nil
		}
		if resp.Alloc.Terminated() || resp.Alloc.ClientStatus == structs.AllocClientStatusUnknown {
			p.nodeID = resp.Alloc.NodeID
			if job := resp.Alloc.Job; job != nil {
				if group := job.LookupTaskGroup(resp.Alloc.TaskGroup); group != nil {
					for _, task := range group.Tasks {
						p.prevTasks = append(p.prevTasks, task.Name)
					}
				}
			}
			return nil
		}

		// Update the query index and requery.
		if resp.Index > req.MinQueryIndex {
			req.AllowStale = true
			req.MinQueryIndex = resp.Index
		}
	}

	return ctx.Err()
}

// Migrate alloc data from a remote node if the new alloc has migration
// enabled. The data comes straight from the node of the previous allocation
// or through the servers (migrateAllocDir); an error means it did not come,
// and the caller starts the allocation without it. The metrics carry the
// path of the last attempt.
func (p *remotePrevAlloc) Migrate(ctx context.Context, dest *allocdir.AllocDir) error {
	if !p.migrate {
		// Volume wasn't configured to be migrated, return early
		return nil
	}

	p.waitingLock.Lock()
	p.migrating = true
	p.waitingLock.Unlock()
	defer func() {
		p.waitingLock.Lock()
		p.migrating = false
		p.waitingLock.Unlock()
	}()

	start := time.Now()
	received, err := p.migrateTo(ctx, dest)
	labels := append(slices.Clone(p.metricLabels), metrics.Label{Name: "path", Value: p.lastPath()})
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			metrics.IncrCounterWithLabels([]string{"client", "allocs", "migrate", "failed"}, 1, labels)
		}
		return err
	}

	metrics.IncrCounterWithLabels([]string{"client", "allocs", "migrate", "bytes"}, float32(received), labels)
	metrics.MeasureSinceWithLabels([]string{"client", "allocs", "migrate", "duration"}, start, labels)
	// The logger names the allocation and the previous one
	// (migratorLogger).
	p.logger.Info("migrated the data of the previous allocation", "path", p.lastPath(), "bytes", received)
	return nil
}

// migrateTo moves the data of the previous allocation into dest and returns
// the size of the snapshot it received.
func (p *remotePrevAlloc) migrateTo(ctx context.Context, dest *allocdir.AllocDir) (int64, error) {
	p.logger.Debug("copying from remote previous alloc")

	path, pathErr := p.firstPath()
	p.relayOnly = path == migratePathRelay
	p.setPath(path)

	if p.nodeID == "" {
		// Wait found no previous allocation: it was garbage collected,
		// and its data with it.
		return 0, fmt.Errorf("previous allocation %s was garbage collected", p.prevAllocID)
	}
	if pathErr != nil {
		return 0, pathErr
	}

	prevAllocDir, received, err := p.migrateAllocDir(ctx)
	if err != nil {
		return 0, err
	}

	// A client that ended after this step migrates again, as no task had started
	for _, dir := range p.targets(dest) {
		if err := os.RemoveAll(dir); err != nil {
			prevAllocDir.Destroy()
			return 0, fmt.Errorf("failed to remove the data of an earlier migration: %w", err)
		}
	}
	if err := dest.Move(prevAllocDir, p.tasks); err != nil {
		// cleanup on error
		prevAllocDir.Destroy()
		return 0, err
	}

	if err := prevAllocDir.Destroy(); err != nil {
		p.logger.Error("error destroying alloc dir",
			"error", err, "previous_alloc_dir", prevAllocDir.AllocDir)
	}
	return received, nil
}

// targets returns the directories of dest that the migration fills.
func (p *remotePrevAlloc) targets(dest *allocdir.AllocDir) []string {
	dirs := []string{filepath.Join(dest.SharedDir, allocdir.SharedDataDir)}
	for _, task := range p.tasks {
		dirs = append(dirs, filepath.Join(dest.AllocDir, task.Name, allocdir.TaskLocal))
	}
	return dirs
}

// firstPath returns the path of the first attempt of the migration, by the
// mode of this node and what the servers named (the path table of the direct
// path):
//
//   - relay mode takes the relay;
//   - the direct path needs an old node in the datacenter of this node, an
//     address and a direct token from the servers, and tls.rpc on this node;
//   - without it, auto mode takes the relay, and direct mode does not
//     migrate: firstPath returns the direct path and the reason as an error.
func (p *remotePrevAlloc) firstPath() (string, error) {
	if p.mode == config.AllocMigrateRelay {
		return migratePathRelay, nil
	}

	var reason string
	tc := p.config.TLSConfig
	switch d := p.direct; {
	case d == nil:
		reason = "the servers named no direct path to the previous allocation"
	case d.Datacenter != p.config.Node.Datacenter:
		// Never across datacenters, whatever the network allows.
		reason = "the previous allocation is in datacenter " + d.Datacenter
	case d.Address == "" || d.Token == "":
		reason = "the previous node has no direct listener"
	case tc == nil || !tc.EnableRPC:
		reason = "tls.rpc is off on this node"
	default:
		return migratePathDirect, nil
	}

	if p.mode == config.AllocMigrateDirect {
		return migratePathDirect, errors.New("direct mode, " + reason)
	}
	p.logger.Debug("no direct path to the previous alloc, using the relay", "reason", reason)
	return migratePathRelay, nil
}

var (
	// errMigrateUnreachable is the error of an attempt of a migration that
	// could not open the stream to a server.
	errMigrateUnreachable = errors.New("no stream to the servers")

	// errMigrateDirectUnreachable is the error of an attempt on the direct
	// path whose connection could not be made: the dial was refused or
	// did not complete within the dial timeout, the TLS handshake failed
	// (the listener of the old node closes a connection over its per-IP
	// limit before the handshake), or the connection was closed before the
	// first answer frame (with TLS 1.3 the old node refuses the certificate
	// of this node only after this side finished the handshake). In auto
	// mode the migration takes the relay instead; in direct mode it is
	// retried.
	errMigrateDirectUnreachable = errors.New("no direct connection to the previous node")

	// errMigrateDirectClosed is the error, beside
	// errMigrateDirectUnreachable, of an attempt on the direct path whose
	// connection the old node accepted and then closed in the TLS
	// handshake, as its listener does over its connection caps: the
	// listener is alive and busy.
	errMigrateDirectClosed = errors.New("the previous node closed the connection in the TLS handshake")

	// errMigrateInterrupted is the error of an attempt of a migration whose
	// stream ended before the snapshot was complete: a server or a node
	// restarted or lost its connection, or nothing came for too long.
	errMigrateInterrupted = errors.New("the stream of the snapshot was interrupted")
)

// migrateErrRetryable reports whether another attempt of a migration may
// succeed where this one failed: when the stream or the direct connection
// could not be opened or was cut, when the servers had no connection to the
// node of the previous allocation (it may be reconnecting to another server),
// on an internal error of a server, or when the old node was busy with other
// snapshots (code 503 from its direct listener, after it held the request for
// a free transfer; auto mode takes the relay on it before it gets here, see
// fetch). A refusal, an unknown allocation or node, a snapshot the previous
// node could not make and a snapshot this node refuses (a name or a link that
// leaves the alloc dir) are final, on either path; in auto mode a forbidden
// (403) or not-found (404) answer of the direct listener takes the relay
// first.
func migrateErrRetryable(err error) bool {
	if errors.Is(err, errMigrateUnreachable) || errors.Is(err, errMigrateInterrupted) ||
		errors.Is(err, errMigrateDirectUnreachable) {
		return true
	}
	var rpcErr *cstructs.RpcError
	if errors.As(err, &rpcErr) {
		if structs.IsErrNoNodeConn(rpcErr) {
			return true
		}
		return rpcErr.Code == nil || *rpcErr.Code >= 500
	}
	return false
}

// migrateAllocDir migrates a remote alloc dir to the local node: it builds a
// temporary alloc dir for the previous allocation and streams its snapshot
// into it, on the path of the attempt (fetch). An attempt that fails for a
// reason that may pass (migrateErrRetryable) is made again from the start,
// in a fresh temporary dir, up to migrateAttempts times. In direct mode a
// busy answer of the old node (migrateErrBusy) is asked again without
// counting, until migrateBusyBudget after the first attempt. The caller is
// responsible for calling Destroy on the returned allocdir if no error
// occurs.
func (p *remotePrevAlloc) migrateAllocDir(ctx context.Context) (*allocdir.AllocDir, int64, error) {
	base := p.retryWait
	if base <= 0 {
		base = migrateRetryWait
	}
	budget := p.busyBudget
	if budget <= 0 {
		budget = migrateBusyBudget
	}
	wait, busyWait := base, base

	start := time.Now()
	busy := 0
	for attempt := 1; ; {
		prevAllocDir := allocdir.NewAllocDir(p.logger, p.config.AllocDir, p.prevAllocID)
		// A client that ended during a migration left a part of it
		if err := prevAllocDir.Destroy(); err != nil {
			return nil, 0, fmt.Errorf("error removing the rest of an earlier migration of alloc %q: %w", p.prevAllocID, err)
		}
		if err := prevAllocDir.Build(); err != nil {
			return nil, 0, fmt.Errorf("error building alloc dir for previous alloc %q: %w", p.prevAllocID, err)
		}

		attemptStart := time.Now()
		received, err := p.fetch(ctx, prevAllocDir.AllocDir)
		if err == nil {
			return prevAllocDir, received, nil
		}
		prevAllocDir.Destroy()

		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, 0, ctxErr
		}

		var pause time.Duration
		if p.mode == config.AllocMigrateDirect && migrateErrBusy(err, received) {
			busy++
			elapsed := time.Since(start)
			if elapsed >= budget {
				p.logger.Warn("the previous node stayed busy for the busy budget of direct mode, giving up",
					"error", err, "budget", budget, "busy_answers", busy, "attempts", attempt-1)
				return nil, 0, fmt.Errorf("%w (the previous node stayed busy for %s, the busy budget of direct mode)",
					err, budget)
			}
			// A busy answer after the listener's wait already waited:
			// the pause is the backoff less the time of the attempt, at
			// least a fifth of the first wait, never past the budget.
			pause = max(busyWait-time.Since(attemptStart), base/5)
			pause += helper.RandomStagger(pause / 4)
			pause = min(pause, budget-elapsed)
			busyWait = min(2*busyWait, migrateRetryMaxWait)
			p.logger.Info("the previous node is busy, asking again", "error", err, "busy_answers", busy,
				"wait", pause, "busy_budget_left", budget-elapsed)
		} else {
			if !migrateErrRetryable(err) {
				return nil, 0, err
			}
			if attempt >= migrateAttempts {
				return nil, 0, fmt.Errorf("%w (gave up after %d attempts)", err, attempt)
			}
			p.logger.Warn("migration of previous alloc failed, retrying", "error", err, "attempt", attempt,
				"path", p.lastPath(), "wait", wait)
			pause = wait
			wait = min(2*wait, migrateRetryMaxWait)
			attempt++
		}

		timer, stop := helper.NewSafeTimer(pause)
		select {
		case <-timer.C:
		case <-ctx.Done():
			stop()
			return nil, 0, ctx.Err()
		}
	}
}

// migrateErrBusy reports whether err, the error of an attempt on the direct
// path after received bytes of the snapshot, is a busy answer that only a
// live listener gives: 503 before any data (its transfers stayed taken for
// its wait), or a connection it accepted and closed in the TLS handshake
// (errMigrateDirectClosed: its connection caps, or its close for a TLS
// reload).
func migrateErrBusy(err error, received int64) bool {
	if errors.Is(err, errMigrateDirectClosed) {
		return true
	}
	var rpcErr *cstructs.RpcError
	return received == 0 && errors.As(err, &rpcErr) && rpcErr.Code != nil && *rpcErr.Code == 503
}

// fetch makes one attempt of a migration into dest, on the direct path unless
// the migration takes the relay. In auto mode, a direct connection that
// cannot be made (errMigrateDirectUnreachable), or an old node that answers
// busy (503), forbidden (403) or not found (404) before any data, sends this
// attempt and every later one to the relay: the relay has no transfer cap,
// and the servers check the request again, so a busy old node or a stale
// address does not cost the data. A direct stream cut after its first frame
// stays on the direct path. It returns the size of the snapshot it received.
func (p *remotePrevAlloc) fetch(ctx context.Context, dest string) (int64, error) {
	if p.relayOnly {
		p.setPath(migratePathRelay)
		return p.fetchRelay(ctx, dest)
	}

	p.setPath(migratePathDirect)
	received, err := p.fetchDirect(ctx, dest)
	if err == nil || p.mode == config.AllocMigrateDirect || ctx.Err() != nil {
		return received, err
	}

	// Nothing was written into dest: no data frame came.
	switch reason, declined := directAnswerForRelay(err, received); {
	case errors.Is(err, errMigrateDirectUnreachable):
		p.logger.Info("no direct connection to the previous node, using the relay", "error", err)
	case declined:
		p.logger.Info("the previous node did not send the data directly, using the relay",
			"reason", reason, "error", err)
	default:
		return received, err
	}
	p.relayOnly = true
	p.setPath(migratePathRelay)
	return p.fetchRelay(ctx, dest)
}

// directAnswerForRelay reports whether err, the answer of the old node on the
// direct path after received bytes of the snapshot, makes auto mode take the
// relay, and why: busy (503: its transfers are taken), forbidden (403: a
// token it does not accept, such as another node at a stale address) or not
// found (404: it has no such allocation), before any data. A bad request
// (400) and a snapshot the old node could not make (500) are not.
func directAnswerForRelay(err error, received int64) (string, bool) {
	var rpcErr *cstructs.RpcError
	if received != 0 || !errors.As(err, &rpcErr) || rpcErr.Code == nil {
		return "", false
	}
	switch *rpcErr.Code {
	case 503:
		return "busy (503)", true
	case 403:
		return "forbidden (403)", true
	case 404:
		return "not found (404)", true
	default:
		return "", false
	}
}

// fetchRelay makes one attempt of a migration through the servers: it asks
// them for the snapshot of the previous allocation (the Allocations.Snapshot
// streaming RPC, with the secret ID of this node and the migrate token) and
// writes it into dest. It returns the size of the snapshot it received.
func (p *remotePrevAlloc) fetchRelay(ctx context.Context, dest string) (int64, error) {
	handler, err := p.rpc.RemoteStreamingRpcHandler(cstructs.AllocSnapshotRPCMethod)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", errMigrateUnreachable, err)
	}

	local, remote := net.Pipe()
	handlerDone := make(chan struct{})
	go func() {
		defer close(handlerDone)
		handler(remote)
	}()
	defer func() {
		local.Close()
		<-handlerDone
	}()

	// A cancelled migration closes the stream: a read blocked on it ends.
	stopAfter := context.AfterFunc(ctx, func() { local.Close() })
	defer stopAfter()

	idle := p.idleTimeout
	if idle <= 0 {
		idle = migrateIdleTimeout
	}

	req := cstructs.AllocSnapshotRequest{
		AllocID:      p.prevAllocID,
		MigrateToken: p.migrateToken,
		QueryOptions: structs.QueryOptions{
			Region:    p.config.Region,
			AuthToken: p.config.Node.SecretID,
		},
	}
	if err := local.SetWriteDeadline(time.Now().Add(idle)); err != nil {
		return 0, fmt.Errorf("%w: %w", errMigrateInterrupted, err)
	}
	if err := codec.NewEncoder(local, structs.MsgpackHandle).Encode(&req); err != nil {
		return 0, fmt.Errorf("%w: sending the request: %w", errMigrateInterrupted, err)
	}

	sr := &snapshotReader{
		conn:    local,
		decoder: codec.NewDecoder(local, structs.MsgpackHandle),
		idle:    idle,
	}
	return p.receiveSnapshot(ctx, sr, dest)
}

// receiveSnapshot writes the snapshot that sr reads into dest and returns its
// size. The same receiver, with its checks, serves both paths.
func (p *remotePrevAlloc) receiveSnapshot(ctx context.Context, sr *snapshotReader, dest string) (int64, error) {
	if err := p.streamAllocDir(ctx, io.NopCloser(sr), dest); err != nil {
		return sr.received, err
	}

	// The tar stream ended; the snapshot is complete only if its last frame
	// says so.
	if _, err := io.Copy(io.Discard, sr); err != nil {
		return sr.received, err
	}
	return sr.received, nil
}

// fetchDirect makes one attempt of a migration on the direct path: it
// connects to the listener of the node of the previous allocation, sends one
// AllocDirectSnapshotRequest with the migrate token and the direct token, and
// writes the snapshot that comes back into dest. The answer is the frames of
// the relay. It returns the size of the snapshot it received; a connection
// that cannot be made fails with errMigrateDirectUnreachable.
func (p *remotePrevAlloc) fetchDirect(ctx context.Context, dest string) (int64, error) {
	conn, err := p.dialDirect(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	// A cancelled migration closes the connection: a read blocked on it
	// ends.
	stopAfter := context.AfterFunc(ctx, func() { conn.Close() })
	defer stopAfter()

	idle := p.idleTimeout
	if idle <= 0 {
		idle = migrateIdleTimeout
	}

	req := cstructs.AllocDirectSnapshotRequest{
		AllocID:      p.prevAllocID,
		MigrateToken: p.migrateToken,
		DirectToken:  p.direct.Token,
	}
	var raw []byte
	if err := codec.NewEncoderBytes(&raw, structs.MsgpackHandle).Encode(&req); err != nil {
		return 0, fmt.Errorf("encoding the request: %w", err)
	}
	if err := conn.SetWriteDeadline(time.Now().Add(idle)); err != nil {
		return 0, fmt.Errorf("%w: %w", errMigrateDirectUnreachable, err)
	}
	if _, err := conn.Write(raw); err != nil {
		return 0, fmt.Errorf("%w: sending the request: %w", errMigrateDirectUnreachable, err)
	}

	sr := &snapshotReader{
		conn:         conn,
		decoder:      codec.NewDecoder(conn, structs.MsgpackHandle),
		idle:         idle,
		closedSilent: errMigrateDirectUnreachable,
	}
	return p.receiveSnapshot(ctx, sr, dest)
}

// dialDirect connects to the listener of the direct path of the old node.
// The connect and the TLS handshake share one timeout,
// migrateDirectDialTimeout. A connection that cannot be made fails with
// errMigrateDirectUnreachable, and one that the old node accepted and then
// closed in the TLS handshake with errMigrateDirectClosed as well; a
// cancelled migration fails with the error of ctx.
func (p *remotePrevAlloc) dialDirect(ctx context.Context) (net.Conn, error) {
	tlsConf, err := directTLSConfig(p.config.TLSConfig, p.config.Region)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errMigrateDirectUnreachable, err)
	}

	timeout := p.dialTimeout
	if timeout <= 0 {
		timeout = migrateDirectDialTimeout
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	unreachable := func(err error) error {
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("not connected within %s", timeout)
		}
		return fmt.Errorf("%w: %s: %w", errMigrateDirectUnreachable, p.direct.Address, err)
	}

	// The connect and the handshake apart: only the error of the handshake
	// can be the close of a listener over its connection caps.
	raw, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", p.direct.Address)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, unreachable(err)
	}
	conn := tls.Client(raw, tlsConf)
	if err := conn.HandshakeContext(dialCtx); err != nil {
		conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if dialCtx.Err() == nil && closedInHandshake(err) {
			return nil, fmt.Errorf("%w: %w: %s: %w", errMigrateDirectUnreachable, errMigrateDirectClosed,
				p.direct.Address, err)
		}
		return nil, unreachable(err)
	}

	// A listener that offers no protocol is not the direct path.
	if proto := conn.ConnectionState().NegotiatedProtocol; proto != cstructs.AllocDirectSnapshotALPN {
		conn.Close()
		return nil, fmt.Errorf("%w: %s does not speak %s", errMigrateDirectUnreachable,
			p.direct.Address, cstructs.AllocDirectSnapshotALPN)
	}
	return conn, nil
}

// closedInHandshake reports whether err, the error of a TLS handshake on a
// TCP connection that was made, is the close of the connection by the peer:
// the end of the stream, or a read or write on the connection that failed
// (a reset). A refusal in TLS (an alert, a certificate this side refuses) is
// not, nor a timeout.
func closedInHandshake(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && !opErr.Timeout() && (opErr.Op == "read" || opErr.Op == "write")
}

// directTLSConfig returns the TLS configuration of a connection on the
// direct path: the agent certificate of this node, which the old node
// requires; the CA of the agent, against which the certificate of the old
// node is verified, with the name of a client of the region; and the protocol
// AllocDirectSnapshotALPN.
func directTLSConfig(tc *nconfig.TLSConfig, region string) (*tls.Config, error) {
	if tc == nil || !tc.EnableRPC {
		return nil, errors.New("tls.rpc is off on this node")
	}
	tw, err := tlsutil.NewTLSConfiguration(tc, true, true)
	if err != nil {
		return nil, err
	}
	outgoing, err := tw.OutgoingTLSConfig()
	if err != nil {
		return nil, err
	}
	if outgoing == nil {
		return nil, errors.New("no outgoing TLS configuration")
	}

	conf := outgoing.Clone()
	// OutgoingTLSConfig leaves the name of a peer unchecked unless
	// verify_server_hostname is on; here it is always checked.
	conf.InsecureSkipVerify = false
	conf.ServerName = "client." + region + ".norca"
	conf.NextProtos = []string{cstructs.AllocDirectSnapshotALPN}
	conf.MinVersion = max(conf.MinVersion, tls.VersionTLS12)
	return conf, nil
}

// snapshotReader reads the tar stream of a snapshot from the frames of an
// Allocations.Snapshot stream or of a direct connection. It returns io.EOF
// after the last frame of a complete snapshot, the error of an error frame (a
// *cstructs.RpcError), and errMigrateInterrupted when the stream ends before
// the last frame or brings no frame for idle. With closedSilent set, a
// stream that ends before its first frame, not by the idle timeout, fails
// with closedSilent instead.
type snapshotReader struct {
	conn         net.Conn
	decoder      *codec.Decoder
	idle         time.Duration
	closedSilent error
	buf          []byte
	ended        bool
	frames       int
	received     int64
}

func (r *snapshotReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.ended {
			return 0, io.EOF
		}
		if err := r.conn.SetReadDeadline(time.Now().Add(r.idle)); err != nil {
			return 0, fmt.Errorf("%w: %w", errMigrateInterrupted, err)
		}

		var frame cstructs.AllocSnapshotFrame
		if err := r.decoder.Decode(&frame); err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return 0, fmt.Errorf("%w: nothing came for %s", errMigrateInterrupted, r.idle)
			}
			if r.frames == 0 && r.closedSilent != nil {
				return 0, fmt.Errorf("%w: closed before the answer: %w", r.closedSilent, err)
			}
			return 0, fmt.Errorf("%w: %w", errMigrateInterrupted, err)
		}
		r.frames++
		if frame.Error != nil {
			return 0, frame.Error
		}
		r.received += int64(len(frame.Payload))
		r.buf = frame.Payload
		r.ended = frame.End
	}

	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

// maxSnapshotErrorSize bounds the error message a previous node may send in
// place of a snapshot, so that a broken or hostile node cannot make this client
// allocate an arbitrary amount of memory.
const maxSnapshotErrorSize = 64 * 1024

// snapshotEntryPath checks the name of an entry of an alloc dir snapshot and
// returns it as a path relative to the destination. A snapshot holds only the
// shared data dir (alloc/data) and the local dirs of the tasks
// (<task>/local), the way AllocDir.Snapshot writes it, so any other name, an
// absolute one, or one that leaves the destination is refused. The second
// result reports whether the entry is the top of one of these dirs: AllocDir.Move
// moves those into the new alloc dir, so they must be plain directories.
func snapshotEntryPath(name string) (string, bool, error) {
	clean := path.Clean(name)
	if !filepath.IsLocal(filepath.FromSlash(clean)) {
		return "", false, fmt.Errorf("snapshot entry %q is outside the alloc dir", name)
	}

	parts := strings.Split(clean, "/")
	inData := len(parts) >= 2 && parts[0] == allocdir.SharedAllocName && parts[1] == allocdir.SharedDataDir
	inLocal := len(parts) >= 2 && parts[1] == allocdir.TaskLocal
	if !inData && !inLocal {
		return "", false, fmt.Errorf("snapshot entry %q is neither in the data dir nor in a task's local dir", name)
	}

	return filepath.FromSlash(clean), len(parts) == 2, nil
}

// stream remote alloc to dir to a local path. Caller should cleanup dest on
// error.
//
// The snapshot comes from another node and is not trusted: every entry is
// checked by snapshotEntryPath, and every write goes through an os.Root opened
// on dest, so neither a crafted name nor a symlink of the snapshot can make
// this client write outside dest.
func (p *remotePrevAlloc) streamAllocDir(ctx context.Context, resp io.ReadCloser, dest string) error {
	p.logger.Debug("streaming snapshot of previous alloc", "destination", dest)
	tr := tar.NewReader(resp)
	defer resp.Close()

	root, err := os.OpenRoot(dest)
	if err != nil {
		return fmt.Errorf("error opening alloc dir %q for previous alloc %q: %w", dest, p.prevAllocID, err)
	}
	defer root.Close()

	// Cache effective uid as we only run Chown if we're root
	euid := syscall.Geteuid()

	canceled := func() bool {
		select {
		case <-ctx.Done():
			p.logger.Info("migration of previous alloc canceled")
			return true
		default:
			return false
		}
	}

	// if we see this file, there was an error on the remote side
	errorFilename := allocdir.SnapshotErrorFilename(p.prevAllocID)

	buf := make([]byte, 1024)
	for !canceled() {
		// Get the next header
		hdr, err := tr.Next()

		// Snapshot has ended
		if err == io.EOF {
			return nil
		}

		if err != nil {
			return fmt.Errorf("error streaming previous alloc %q for new alloc %q: %w",
				p.prevAllocID, p.allocID, err)
		}

		if hdr.Name == errorFilename {
			// Error snapshotting on the remote side, try to read
			// the message out of the file and return it.
			errBuf, err := io.ReadAll(io.LimitReader(tr, maxSnapshotErrorSize))
			if err != nil {
				return fmt.Errorf("error streaming previous alloc %q for new alloc %q; failed reading error message: %w",
					p.prevAllocID, p.allocID, err)
			}
			return fmt.Errorf("error streaming previous alloc %q for new alloc %q: %s",
				p.prevAllocID, p.allocID, string(errBuf))
		}

		name, top, err := snapshotEntryPath(hdr.Name)
		if err != nil {
			return fmt.Errorf("error streaming previous alloc %q for new alloc %q: %w",
				p.prevAllocID, p.allocID, err)
		}
		if top && hdr.Typeflag != tar.TypeDir {
			return fmt.Errorf("error streaming previous alloc %q for new alloc %q: snapshot entry %q must be a directory",
				p.prevAllocID, p.allocID, hdr.Name)
		}

		// Only the permission bits are kept: a snapshot never creates
		// setuid, setgid or sticky files on this node.
		perm := os.FileMode(hdr.Mode) & os.ModePerm

		if euid == 0 {
			if hdr.Uid, err = p.ownerHere(hdr.Uid, hdr.Uname, false); err != nil {
				return err
			}
			if hdr.Gid, err = p.ownerHere(hdr.Gid, hdr.Gname, true); err != nil {
				return err
			}
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			// If the header is for a directory we create the directory
			if err := root.MkdirAll(name, perm); err != nil {
				return fmt.Errorf("error creating directory: %w", err)
			}

			// Can't change owner if not root or on Windows.
			if euid == 0 {
				if err := root.Lchown(name, hdr.Uid, hdr.Gid); err != nil {
					return fmt.Errorf("error chowning directory %v", err)
				}
			}
		case tar.TypeSymlink:
			// If the header is for a symlink we create the symlink. Its
			// target is not checked: the task can create any symlink in
			// these dirs itself, and the writes below cannot follow a
			// symlink out of dest.
			if err := root.Symlink(hdr.Linkname, name); err != nil {
				return fmt.Errorf("error creating symlink: %v", err)
			}
			if euid == 0 {
				if err := root.Lchown(name, hdr.Uid, hdr.Gid); err != nil {
					return fmt.Errorf("error chowning symlink: %w", err)
				}
			}
		case tar.TypeReg:
			// If the header is a file, we write to a file
			if err := p.streamFile(root, name, perm, hdr, euid, tr, buf, canceled); err != nil {
				return err
			}
		}
	}

	if canceled() {
		return ctx.Err()
	}

	return nil
}

// ownerHere returns the user or group that a file of the snapshot belongs to on this node. id is
// the number on the previous node, and name what that says of it, which is not trusted beyond the
// name of a task. A dynamic user of the previous node is another one here: that of the same task.
// Where the task is not known, the file belongs to nobody, as any number of the range may be the
// user of another allocation.
func (p *remotePrevAlloc) ownerHere(id int, name string, group bool) (int, error) {
	task, dynamicUser := dynamic.ParseOwnerName(name)
	if dynamicUser && p.ids != nil && p.isTask(task) {
		if err := p.ids.Assign(p.allocID, task); err != nil {
			return 0, err
		}
		return int(p.ids.Of(p.allocID, task)), nil
	}
	if !dynamicUser && !p.ids.InRange(id) {
		return id, nil
	}
	uid, gid, _, err := dynamic.LookupUser("nobody")
	if group {
		return gid, err
	}
	return uid, err
}

// isTask returns whether the group of the allocation, or that of the previous one, has the task.
func (p *remotePrevAlloc) isTask(name string) bool {
	return slices.Contains(p.prevTasks, name) ||
		slices.ContainsFunc(p.tasks, func(t *structs.Task) bool { return t.Name == name })
}

// streamFile writes the content of the current tar entry to name in root.
func (p *remotePrevAlloc) streamFile(root *os.Root, name string, perm os.FileMode, hdr *tar.Header,
	euid int, tr *tar.Reader, buf []byte, canceled func() bool) error {
	f, err := root.Create(name)
	if err != nil {
		return fmt.Errorf("error creating file: %v", err)
	}
	defer f.Close()

	// Setting the permissions of the file as the origin.
	if err := f.Chmod(perm); err != nil {
		return fmt.Errorf("error chmoding file %v", err)
	}

	// Can't change owner if not root or on Windows.
	if euid == 0 {
		if err := f.Chown(hdr.Uid, hdr.Gid); err != nil {
			return fmt.Errorf("error chowning file %v", err)
		}
	}

	// We write in chunks so that we can test if the client
	// is still alive
	for !canceled() {
		n, err := tr.Read(buf)
		if n > 0 && (err == nil || err == io.EOF) {
			if _, err := f.Write(buf[:n]); err != nil {
				return fmt.Errorf("error writing to file %q: %v", f.Name(), err)
			}
		}

		if err != nil {
			if err != io.EOF {
				return fmt.Errorf("error reading snapshot: %w", err)
			}
			return nil
		}
	}

	return nil
}

// NoopPrevAlloc does not block or migrate on a previous allocation and never
// returns an error.
type NoopPrevAlloc struct{}

// Wait returns nil immediately.
func (NoopPrevAlloc) Wait(context.Context) error { return nil }

// Migrate returns nil immediately.
func (NoopPrevAlloc) Migrate(context.Context, *allocdir.AllocDir) error { return nil }

func (NoopPrevAlloc) IsWaiting() bool   { return false }
func (NoopPrevAlloc) IsMigrating() bool { return false }
