// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package volumewatcher

import (
	"context"
	"maps"
	"time"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	log "github.com/hashicorp/go-hclog"
	memdb "github.com/hashicorp/go-memdb"
	multierror "github.com/hashicorp/go-multierror"
)

// volumeWatcher is used to watch a single volume and trigger the
// scheduler when allocation health transitions.
type volumeWatcher struct {
	// v is the volume being watched
	v *structs.CSIVolume

	// state is the state that is watched for state changes.
	state *state.StateStore

	// server interface for CSI client RPCs
	rpc CSIVolumeRPC

	// the ACL needed to send RPCs
	leaderAcl string

	logger log.Logger

	// clean room bugfix: the own ctx and exitFn fields were never set
	// and have been removed; the watcher is cancelled through shutdownCtx
	shutdownCtx context.Context // parent context

	// clean room bugfix: deleteFn removed the map entry unconditionally
	// after the watch goroutine had already decided to exit, so it could
	// remove a newer watcher (another leadership term) and raced with
	// Notify. removeFn is called before exiting and reports whether the
	// goroutine may exit (see Watcher.remove)
	removeFn func() bool

	// quiescentTimeout is the time we wait until the volume has "settled"
	// before stopping the child watcher goroutines
	quiescentTimeout time.Duration

	// releaseRetryMin and releaseRetryMax are the pauses after a failed
	// release (see Watcher)
	releaseRetryMin, releaseRetryMax time.Duration

	// settleTime is the pause before the changes of allocations and nodes are
	// looked at (see Watcher)
	settleTime time.Duration

	// updateCh is triggered when there is an updated volume
	updateCh chan *structs.CSIVolume
}

// newVolumeWatcher returns a volume watcher that is used to watch
// volumes
func newVolumeWatcher(parent *Watcher, vol *structs.CSIVolume) *volumeWatcher {

	w := &volumeWatcher{
		updateCh:         make(chan *structs.CSIVolume, 1),
		v:                vol,
		state:            parent.state,
		rpc:              parent.rpc,
		leaderAcl:        parent.leaderAcl,
		logger:           parent.logger.With("volume_id", vol.ID, "namespace", vol.Namespace),
		shutdownCtx:      parent.ctx,
		quiescentTimeout: parent.quiescentTimeout,
		releaseRetryMin:  parent.releaseRetryMin,
		releaseRetryMax:  parent.releaseRetryMax,
		settleTime:       parent.settleTime,
	}
	key := structs.NamespacedID{ID: vol.ID, Namespace: vol.Namespace}
	w.removeFn = func() bool { return parent.remove(key, w) }

	// Start the long lived watcher that scans for allocation updates.
	//
	// clean room bugfix: the running flag and the restart in Notify are
	// gone. A watcher found in the parent's watch list now always has a
	// live goroutine, because the goroutine leaves the list (under the
	// parent's lock) before it exits. Before, Notify could start a second
	// goroutine for a watcher whose first goroutine was about to remove
	// it from the list, leaving an untracked goroutine behind
	w.logger.Trace("starting watcher")
	go w.watch()
	return w
}

// Notify signals an update to the tracked volume. It is called with the
// parent's lock held, so it must not block.
func (vw *volumeWatcher) Notify(v *structs.CSIVolume) {
	// clean room bugfix: this was a blocking send. While the watch
	// goroutine was in a slow Unpublish RPC with an update already queued,
	// it blocked with the parent's lock held, stalling every other volume
	// and the leader step-down (SetEnabled needs the lock to cancel
	// shutdownCtx). If the goroutine was instead exiting it waited for
	// the same lock in deleteFn, a deadlock. updateCh only wakes the
	// goroutine (it re-reads the volume from the state store), so an
	// update that is already queued covers this one.
	select {
	case vw.updateCh <- v:
	default:
	}
}

// watch is the long-running function that watches for changes to a volume.
// Each pass steps the volume's claims through the various states of reaping
// until the volume has no more claims eligible to be reaped. A pass that fails
// is made again after a pause, as a failed release writes nothing that would
// wake the watcher.
//
// While the volume has claims in use, their allocations and nodes are watched
// too: nothing writes the volume when a node is lost, and its client is not
// there to release the claims. Such a change releases only the claims that no
// client will release. The others are left to their clients, which are just
// unmounting the volume.
func (vw *volumeWatcher) watch() {
	timer, stop := helper.NewSafeTimer(vw.quiescentTimeout)
	defer stop()

	var pause time.Duration // before the next try; 0 when the last pass worked
	var failedAt uint64     // the volume as it was then

	var inUse bool           // the volume has claims that are not released
	var changed <-chan error // an allocation or a node of a claim changed
	var settling bool        // it did, and the timer runs until the next pass
	onlyLost := false        // the pass is for the claims without a client
	var stopWatch context.CancelFunc = func() {}
	defer func() { stopWatch() }()

	for {
		vol, again := vw.v, false
		select {
		// TODO(tgross): currently server->client RPC have no cancellation
		// context, so we can't stop the long-runner RPCs gracefully
		case <-vw.shutdownCtx.Done():
			// the parent has already flushed its watch list
			return
		case vol = <-vw.updateCh:
		case <-changed:
			changed = nil // the next pass watches again
			if pause == 0 {
				settling = true
				timer.Reset(vw.settleTime)
			}
			continue
		case <-timer.C:
			// Wait until the volume has "settled" before stopping this
			// goroutine so that we can handle the burst of updates around
			// freeing claims without having to spin it back up
			again = pause > 0 || settling
			if !again {
				if inUse {
					continue
				}
				if vw.removeFn() {
					vw.logger.Trace("no more claims")
					return
				}
				continue
			}
			if settling {
				onlyLost = true
			}
		}

		isOther := false // another volume changed
		ws := memdb.NewWatchSet()
		err := panics.Pass(vw.logger, "volume", func() error {
			if vol = vw.getVolume(ws, vol); vol == nil {
				return nil
			}
			if isOther = pause > 0 && !again && vol.ModifyIndex == failedAt; isOther {
				return nil
			}
			if !again {
				onlyLost = false
			}
			lost, err := vw.lostClaims(ws, vol)
			if err != nil {
				return err
			}
			if onlyLost {
				maps.DeleteFunc(vol.PastClaims, func(id string, _ *structs.CSIVolumeClaim) bool { return !lost[id] })
			}
			inUse = hasOtherClaims(vol)
			return vw.volumeReap(vol)
		})
		switch {
		case vol == nil:
			if vw.removeFn() {
				return
			}
			continue
		case isOther:
			continue
		}

		stopWatch()
		changed, stopWatch = vw.watchSet(ws)
		settling = false
		if err != nil {
			pause, failedAt = min(max(2*pause, vw.releaseRetryMin), vw.releaseRetryMax), vol.ModifyIndex
			timer.Reset(pause)
			continue
		}
		pause = 0
		timer.Reset(vw.quiescentTimeout)
	}
}

// watchSet returns a channel that gets a value when one of ws changes, until the
// function is called.
func (vw *volumeWatcher) watchSet(ws memdb.WatchSet) (<-chan error, context.CancelFunc) {
	ctx, cancel := context.WithCancel(vw.shutdownCtx)
	return ws.WatchCh(ctx), cancel
}

// lostClaims returns the claims that no client will release: the allocation is
// lost or gone, or its node is down or gone. ws gets what can change that.
func (vw *volumeWatcher) lostClaims(ws memdb.WatchSet, vol *structs.CSIVolume) (map[string]bool, error) {
	lost := map[string]bool{}
	for _, mode := range []struct {
		claims map[string]*structs.CSIVolumeClaim
		allocs map[string]*structs.Allocation
	}{{vol.ReadClaims, vol.ReadAllocs}, {vol.WriteClaims, vol.WriteAllocs}} {
		for id, claim := range mode.claims {
			node, err := vw.state.NodeByID(ws, claim.NodeID)
			if err != nil {
				vw.logger.Error("could not query the node of a claim", "node_id", claim.NodeID, "error", err)
				return nil, err
			}
			alloc := mode.allocs[id]
			lost[id] = alloc == nil || alloc.ClientStatus == structs.AllocClientStatusLost ||
				node == nil || node.Status == structs.NodeStatusDown
		}
	}
	return lost, nil
}

// hasOtherClaims returns whether the volume has claims beside the past ones.
func hasOtherClaims(vol *structs.CSIVolume) bool {
	for _, claims := range []map[string]*structs.CSIVolumeClaim{vol.ReadClaims, vol.WriteClaims} {
		for id := range claims {
			if vol.PastClaims[id] == nil {
				return true
			}
		}
	}
	return false
}

// getVolume returns the tracked volume, fully populated with the current
// state. ws gets its allocations, not the volume: Notify tells of its changes.
func (vw *volumeWatcher) getVolume(ws memdb.WatchSet, vol *structs.CSIVolume) *structs.CSIVolume {
	var err error
	vol, err = vw.state.CSIVolumeByID(nil, vol.Namespace, vol.ID)
	if err != nil {
		vw.logger.Error("could not query for volume", "error", err)
		return nil
	}
	if vol == nil {
		return nil
	}

	vol, err = vw.state.CSIVolumeDenormalize(ws, vol)
	if err != nil {
		vw.logger.Error("could not query allocs for volume", "error", err)
		return nil
	}
	vw.v = vol
	return vol
}

// volumeReap releases the claims that are over and logs what failed.
func (vw *volumeWatcher) volumeReap(vol *structs.CSIVolume) error {
	vw.logger.Trace("releasing unused volume claims")
	err := vw.volumeReapImpl(vol)
	if err != nil {
		vw.logger.Error("error releasing volume claims", "error", err)
	}
	return err
}

// volumeReapImpl unpublished all the volume's PastClaims. PastClaims
// will be populated from nil or terminal allocs when we call
// CSIVolumeDenormalize(), so this assumes we've done so in the caller
func (vw *volumeWatcher) volumeReapImpl(vol *structs.CSIVolume) error {
	var result *multierror.Error
	for _, claim := range vol.PastClaims {
		err := vw.unpublish(vol, claim)
		if err != nil {
			result = multierror.Append(result, err)
		}
	}
	return result.ErrorOrNil()
}

// clean room bugfix: the unused isUnclaimed and collectPastClaims were
// removed; PastClaims are collected by the state store's
// CSIVolumeDenormalize, which getVolume calls.

func (vw *volumeWatcher) unpublish(vol *structs.CSIVolume, claim *structs.CSIVolumeClaim) error {
	vw.logger.Trace("unpublishing volume", "alloc_id", claim.AllocationID)
	req := &structs.CSIVolumeUnpublishRequest{
		VolumeID: vol.ID,
		Claim:    claim,
		WriteRequest: structs.WriteRequest{
			Namespace: vol.Namespace,
			Region:    vw.state.Config().Region,
			AuthToken: vw.leaderAcl,
		},
	}
	err := vw.rpc.Unpublish(req, &structs.CSIVolumeUnpublishResponse{})
	if err != nil {
		return err
	}
	claim.State = structs.CSIVolumeClaimStateReadyToFree
	return nil
}
