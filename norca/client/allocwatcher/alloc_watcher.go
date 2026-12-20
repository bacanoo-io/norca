// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocwatcher

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hclog "github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/hashicorp/go-msgpack/codec"
)

const (
	// getRemoteRetryIntv is minimum interval on which we retry
	// to fetch remote objects. We pick a value between this and 2x this.
	getRemoteRetryIntv = 30 * time.Second

	// migrateAttempts bounds the attempts of a migration of the data of a
	// previous allocation on another node (see migrateErrRetryable).
	migrateAttempts = 5

	// migrateRetryWait is the wait before the second attempt of a
	// migration; it doubles for every further one, up to
	// migrateRetryMaxWait. With five attempts a migration gives up about a
	// minute after the first failure.
	migrateRetryWait    = 5 * time.Second
	migrateRetryMaxWait = 30 * time.Second

	// migrateIdleTimeout ends an attempt of a migration whose stream brings
	// nothing for that long: a node that hangs must not hold the
	// allocation for good.
	migrateIdleTimeout = 2 * time.Minute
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

	Logger hclog.Logger
}

func newMigratorForAlloc(c Config, tg *structs.TaskGroup, watchedAllocID string, m AllocRunnerMeta) config.PrevAllocMigrator {
	logger := c.Logger.Named("alloc_migrator").With("alloc_id", c.Alloc.ID).With("previous_alloc_id", watchedAllocID)

	tasks := tg.Tasks
	migrate := tg.EphemeralDisk != nil && tg.EphemeralDisk.Migrate
	sticky := tg.EphemeralDisk != nil && (tg.EphemeralDisk.Sticky || migrate)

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
			logger:       logger,
		}
	}

	return &remotePrevAlloc{
		allocID:      c.Alloc.ID,
		prevAllocID:  watchedAllocID,
		tasks:        tasks,
		config:       c.Config,
		migrate:      migrate,
		rpc:          c.RPC,
		migrateToken: c.MigrateToken,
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

// Wait on a local alloc to become terminal, exit, or the context to be done.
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

	// retryWait and idleTimeout replace migrateRetryWait and
	// migrateIdleTimeout when set (tests).
	retryWait   time.Duration
	idleTimeout time.Duration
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
// enabled. The data comes through the servers (migrateAllocDir); an error
// means it did not come, and the caller starts the allocation without it.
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
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			metrics.IncrCounterWithLabels([]string{"client", "allocs", "migrate", "failed"}, 1, p.metricLabels)
		}
		return err
	}

	metrics.IncrCounterWithLabels([]string{"client", "allocs", "migrate", "bytes"}, float32(received), p.metricLabels)
	metrics.MeasureSinceWithLabels([]string{"client", "allocs", "migrate", "duration"}, start, p.metricLabels)
	return nil
}

// migrateTo moves the data of the previous allocation into dest and returns
// the size of the snapshot it received.
func (p *remotePrevAlloc) migrateTo(ctx context.Context, dest *allocdir.AllocDir) (int64, error) {
	p.logger.Debug("copying from remote previous alloc")

	if p.nodeID == "" {
		// Wait found no previous allocation: it was garbage collected,
		// and its data with it.
		return 0, fmt.Errorf("previous allocation %s was garbage collected", p.prevAllocID)
	}

	prevAllocDir, received, err := p.migrateAllocDir(ctx)
	if err != nil {
		return 0, err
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

var (
	// errMigrateUnreachable is the error of an attempt of a migration that
	// could not open the stream to a server.
	errMigrateUnreachable = errors.New("no stream to the servers")

	// errMigrateInterrupted is the error of an attempt of a migration whose
	// stream ended before the snapshot was complete: a server or a node
	// restarted or lost its connection, or nothing came for too long.
	errMigrateInterrupted = errors.New("the stream of the snapshot was interrupted")
)

// migrateErrRetryable reports whether another attempt of a migration may
// succeed where this one failed: when the stream could not be opened or was
// cut, when the servers had no connection to the node of the previous
// allocation (it may be reconnecting to another server), or on an internal
// error of a server. A refusal, an unknown allocation or node, a snapshot the
// previous node could not make and a snapshot this node refuses (a name or a
// link that leaves the alloc dir) are final.
func migrateErrRetryable(err error) bool {
	if errors.Is(err, errMigrateUnreachable) || errors.Is(err, errMigrateInterrupted) {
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
// into it, through the servers. An attempt that fails for a reason that may
// pass (migrateErrRetryable) is made again from the start, in a fresh
// temporary dir, up to migrateAttempts times. The caller is responsible for
// calling Destroy on the returned allocdir if no error occurs.
func (p *remotePrevAlloc) migrateAllocDir(ctx context.Context) (*allocdir.AllocDir, int64, error) {
	wait := p.retryWait
	if wait <= 0 {
		wait = migrateRetryWait
	}

	for attempt := 1; ; attempt++ {
		prevAllocDir := allocdir.NewAllocDir(p.logger, p.config.AllocDir, p.prevAllocID)
		if err := prevAllocDir.Build(); err != nil {
			return nil, 0, fmt.Errorf("error building alloc dir for previous alloc %q: %w", p.prevAllocID, err)
		}

		received, err := p.fetchSnapshot(ctx, prevAllocDir.AllocDir)
		if err == nil {
			return prevAllocDir, received, nil
		}
		prevAllocDir.Destroy()

		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, 0, ctxErr
		}
		if !migrateErrRetryable(err) {
			return nil, 0, err
		}
		if attempt >= migrateAttempts {
			return nil, 0, fmt.Errorf("%w (gave up after %d attempts)", err, attempt)
		}

		p.logger.Warn("migration of previous alloc failed, retrying", "error", err, "attempt", attempt, "wait", wait)
		timer, stop := helper.NewSafeTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			stop()
			return nil, 0, ctx.Err()
		}
		wait = min(2*wait, migrateRetryMaxWait)
	}
}

// fetchSnapshot makes one attempt of a migration: it asks the servers for the
// snapshot of the previous allocation (the Allocations.Snapshot streaming
// RPC, with the secret ID of this node and the migrate token) and writes it
// into dest. It returns the size of the snapshot it received.
func (p *remotePrevAlloc) fetchSnapshot(ctx context.Context, dest string) (int64, error) {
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

// snapshotReader reads the tar stream of a snapshot from the frames of an
// Allocations.Snapshot stream. It returns io.EOF after the last frame of a
// complete snapshot, the error of an error frame (a *cstructs.RpcError), and
// errMigrateInterrupted when the stream ends before the last frame or brings
// no frame for idle.
type snapshotReader struct {
	conn     net.Conn
	decoder  *codec.Decoder
	idle     time.Duration
	buf      []byte
	ended    bool
	received int64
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
			return 0, fmt.Errorf("%w: %w", errMigrateInterrupted, err)
		}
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
