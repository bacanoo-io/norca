// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/bus"
	log "github.com/hashicorp/go-hclog"
	"github.com/nats-io/nats.go/jetstream"
)

// federationStallPasses is the number of passes of the reconcile in a row
// after which a mirror whose last sequence stays the same while it lags is
// stalled, and a durable whose ack floor stays the same while messages are
// pending is stuck.
const federationStallPasses = 3

// federationHealInterval is the least time between two rebuilds of the same
// mirror for a lost message (checkFederationMirrorLoss).
const federationHealInterval = 10 * time.Minute

// federationLossCheckMax is the largest number of subjects of a source whose
// mirror is checked for a lost message. It bounds the answer that crosses
// the links.
const federationLossCheckMax = 10_000

// Health states of the mirrors and durables of the federation.
const (
	federationHealthOK      = "ok"
	federationHealthStalled = "stalled"
	federationHealthStuck   = "stuck"
)

// federationHealth keeps what the reconcile of this region learned about the
// health of its mirrors and durables in the passes before, so that each
// change of state is logged once, not on every pass:
//
//   - A mirror (mirror) is in error while NATS reports an error of its setup
//     or its flow control, stalled while it lags and its last sequence stays
//     the same for federationStallPasses passes, and ok otherwise. A mirror
//     whose account is full shows only as stalled: NATS sets no error when it
//     can't store a delivery, it only warns in its own log now and then and
//     takes the delivery again, so the lag does not shrink.
//   - A durable (durable) on a source of this region is stuck while messages
//     are pending and its ack floor stays the same for federationStallPasses
//     passes. A region that is down looks just like a mirror that can't
//     store, or a link that dropped, so a stuck durable is only reported and
//     never deleted: the mirror resumes from it once its region is back, and
//     only the region list removes it.
//   - A mirror whose source holds a message the mirror lacks (loss) is
//     rebuilt at most once per federationHealInterval.
//
// Repeats are harmless above the mirrors: the readers of the pointer take a
// version by (epoch, version), and the capacity and registry readers keep one
// message per subject, so a message delivered again, or a mirror rebuilt from
// its first sequence, changes nothing they act on.
//
// The states of mirrors and durables that are no longer wanted are forgotten
// (forget), so the maps stay bounded by the region list. Only the reconcile
// uses it, from the goroutine of the leader or from a test with the loops
// off; the lock only guards a leader that starts while the last one stops.
type federationHealth struct {
	l        sync.Mutex
	mirrors  map[string]*federationMirrorState
	durables map[string]*federationDurableState
	losses   map[string]*federationLossState
}

// federationMirrorState is what the passes before saw of a mirror.
type federationMirrorState struct {
	state   string
	lastSeq uint64
	// same counts the passes in a row that saw the mirror lag at lastSeq, and
	// moving those that saw it lag at a last sequence that moved.
	same, moving int
}

// federationDurableState is what the passes before saw of a durable.
type federationDurableState struct {
	state string
	floor uint64
	// same counts the passes in a row that saw messages pending with the ack
	// floor at floor.
	same int
}

// federationLossState is what the loss check did to a mirror: when it last
// rebuilt it, and the missing count it last logged, 0 when the mirror was
// found complete since.
type federationLossState struct {
	healed time.Time
	warned int
}

// newFederationHealth returns a health with nothing seen yet.
func newFederationHealth() *federationHealth {
	return &federationHealth{
		mirrors:  map[string]*federationMirrorState{},
		durables: map[string]*federationDurableState{},
		losses:   map[string]*federationLossState{},
	}
}

// mirror takes the info of a mirror read in this pass, and logs a change of
// its state: once at Warn for a state other than ok, with the stream, the
// cause and a remedy, and once at Info on the way back to ok. logger carries
// the source region. The states are:
//
//   - error:<code> while the mirror reports an error (Mirror.Error), whose
//     code is that of NATS;
//   - stalled while the mirror lags (Mirror.Lag > 0) and its last sequence
//     stayed the same for federationStallPasses passes. A stalled mirror
//     stays stalled until it lags no more, or its last sequence moved on
//     federationStallPasses passes in a row: a mirror whose account is full
//     still stores a message now and then, as other streams free room;
//   - ok otherwise.
//
// The Warn carries the account's storage and its limit, read with account
// only then (the caller reads the account at most once per pass). When the
// storage is within margin, the largest message, of the limit, the remedy
// is to raise bus.federation_max_bytes; otherwise to check the link and the
// source region.
func (h *federationHealth) mirror(logger log.Logger, info *jetstream.StreamInfo, account func() (*jetstream.AccountInfo, error), margin int64) {
	h.l.Lock()
	defer h.l.Unlock()

	name := info.Config.Name
	m := h.mirrors[name]
	if m == nil {
		m = &federationMirrorState{state: federationHealthOK}
		h.mirrors[name] = m
	}
	var lag uint64
	var mirrorErr *jetstream.APIError
	if info.Mirror != nil {
		lag, mirrorErr = info.Mirror.Lag, info.Mirror.Error
	}
	switch {
	case lag == 0:
		m.same, m.moving = 0, 0
	case m.same > 0 && m.lastSeq == info.State.LastSeq:
		m.same++
		m.moving = 0
	case m.same > 0:
		m.same = 1
		m.moving++
	default:
		m.same = 1
	}
	m.lastSeq = info.State.LastSeq

	prev := m.state
	state := federationHealthOK
	switch {
	case mirrorErr != nil:
		state = "error:" + strconv.Itoa(int(mirrorErr.ErrorCode))
	case m.same >= federationStallPasses,
		prev == federationHealthStalled && lag > 0 && m.moving < federationStallPasses:
		state = federationHealthStalled
	}
	m.state = state
	if state == prev {
		return
	}
	if state == federationHealthOK {
		logger.Info("federation: the mirror is healthy again", "stream", name, "was", prev)
		return
	}

	args := []any{"stream", name, "state", state, "lag", lag, "last_seq", info.State.LastSeq}
	if mirrorErr != nil {
		args = append(args, "error", mirrorErr.Error())
	}
	remedy := "check the link and the source region"
	acct, err := account()
	switch {
	case err != nil:
		args = append(args, "account_error", err)
	default:
		store, limit := acct.Store, acct.Limits.MaxStore
		args = append(args, "account_store", store, "account_max_store", limit)
		if limit > 0 && int64(store)+margin >= limit {
			remedy = "the account storage is near its limit: raise bus.federation_max_bytes"
		}
	}
	args = append(args, "remedy", remedy)
	msg := "federation: the mirror makes no progress"
	if mirrorErr != nil {
		msg = "federation: the mirror reports an error"
	}
	logger.Warn(msg, args...)
}

// durable takes the info of a durable of a mirror in the region dst, on a
// source stream of this region, read in this pass, and logs a change of its
// state: once at Warn when it becomes stuck, with the stream, the consumer,
// the pending count, whether a mirror is bound to it and the remedy, and once
// at Info on the way back. It is stuck while NumPending + NumAckPending > 0
// and its ack floor stayed the same for federationStallPasses passes. A stuck
// durable is never deleted: a region that is down looks the same.
func (h *federationHealth) durable(logger log.Logger, stream, dst string, info *jetstream.ConsumerInfo) {
	h.l.Lock()
	defer h.l.Unlock()

	key := stream + "/" + info.Name
	d := h.durables[key]
	if d == nil {
		d = &federationDurableState{state: federationHealthOK}
		h.durables[key] = d
	}
	pending := info.NumPending + uint64(max(info.NumAckPending, 0))
	floor := info.AckFloor.Stream
	switch {
	case pending == 0:
		d.same = 0
	case d.same > 0 && d.floor == floor:
		d.same++
	default:
		d.same = 1
	}
	d.floor = floor

	state := federationHealthOK
	if d.same >= federationStallPasses {
		state = federationHealthStuck
	}
	prev := d.state
	d.state = state
	switch {
	case state == prev:
	case state == federationHealthStuck:
		logger.Warn("federation: the durable of a region makes no progress",
			"stream", stream, "consumer", info.Name, "region", dst,
			"pending", pending, "ack_floor", floor, "push_bound", info.PushBound,
			"remedy", fmt.Sprintf("the mirror in %s takes nothing: check that region, its link and its mirror's errors; "+
				"the durable is kept, and it is removed only when %s leaves the region list", dst, dst))
	default:
		logger.Info("federation: the durable of a region makes progress again",
			"stream", stream, "consumer", info.Name, "region", dst)
	}
}

// loss records that the loss check found missing subjects of the mirror of
// stream lacking, and reports whether the mirror may be rebuilt now: not when
// it was rebuilt within federationHealInterval. A rebuild is logged once at
// Warn with the stream and the missing count (logger carries the source
// region). Inside the interval nothing is rebuilt, and a loss is logged once
// at Warn: the first one found after the rebuild (the rebuild did not hold),
// then each change of the missing count. A missing count of 0, a mirror found
// complete, clears what was logged, so the next loss is logged again.
func (h *federationHealth) loss(logger log.Logger, stream string, missing int, now time.Time) bool {
	h.l.Lock()
	defer h.l.Unlock()

	l := h.losses[stream]
	if l == nil {
		l = &federationLossState{}
		h.losses[stream] = l
	}
	if missing <= 0 {
		l.warned = 0
		return false
	}
	if l.healed.IsZero() || now.Sub(l.healed) >= federationHealInterval {
		// Nothing is logged of the rebuilt mirror yet: a loss found in it is
		// logged.
		l.healed, l.warned = now, 0
		logger.Warn("federation: the mirror lacks messages its source holds, rebuilding it from the first sequence",
			"stream", stream, "missing", missing)
		return true
	}
	if l.warned != missing {
		l.warned = missing
		logger.Warn("federation: the mirror lacks messages its source holds; it was rebuilt within the heal interval, so it is kept as it is",
			"stream", stream, "missing", missing, "rebuilt", l.healed, "next_rebuild_after", l.healed.Add(federationHealInterval))
		return false
	}
	logger.Debug("federation: the mirror still lacks messages its source holds", "stream", stream, "missing", missing)
	return false
}

// forget drops the states of the mirrors and durables that are not in the
// sets: mirror streams by name, durables by "<stream>/<consumer>".
func (h *federationHealth) forget(mirrors, durables map[string]bool) {
	h.l.Lock()
	defer h.l.Unlock()

	for name := range h.mirrors {
		if !mirrors[name] {
			delete(h.mirrors, name)
		}
	}
	for name := range h.losses {
		if !mirrors[name] {
			delete(h.losses, name)
		}
	}
	for key := range h.durables {
		if !durables[key] {
			delete(h.durables, key)
		}
	}
}

// federationMirrorLoss compares the subjects of a source with those of its
// mirror, both read with their subject counts. It checks only a mirror that
// is caught up, whose last sequence is at least the source's, so a mirror
// that lags is never taken for one that lost a message, and only a source of
// at most federationLossCheckMax subjects. missing counts the subjects the
// source holds that the mirror lacks or holds fewer times. The count matters
// for the packages: every chunk of an object has the same subject, so a lost
// chunk shows only as a lower count. A mirror that holds more is fine: the
// source's deletes and purges are not mirrored.
func federationMirrorLoss(src, mirror *jetstream.StreamInfo) (missing int, checked bool) {
	if mirror.State.LastSeq < src.State.LastSeq || src.State.NumSubjects > federationLossCheckMax {
		return 0, false
	}
	for subject, n := range src.State.Subjects {
		if mirror.State.Subjects[subject] < n {
			missing++
		}
	}
	return missing, true
}

// checkFederationMirrorLoss finds and heals a mirror of spec that lost a
// message its source still holds. NATS's own setup of a mirror resets its
// durable to the ack floor, and a clustered mirror may acknowledge ahead of
// what it stored, so a mirror can skip a message: neither can always be
// prevented, so the loss is found and healed.
//
// It reads the source over the links (federationStreamInfo): first without
// subjects, and skips the check at debug level when the source holds more
// than federationLossCheckMax subjects; then with the count of every subject.
// It then reads the mirror the same way (federationMirrorLoss). A mirror with
// a lost message is rebuilt (deleted, then made again from the first sequence
// by createFederationMirror, with the generation it recorded) when
// federationHealth.loss allows it, at most once per federationHealInterval.
//
// The rebuild is the only delete of a mirror that the reconcile starts by
// itself, so it rests only on two successful reads: any read that fails, or
// a region that does not answer, returns without acting, and a region that
// does not answer is not read again in the pass. A region already found not
// reachable in the pass is not read, and the stream must be a mirror of spec.
// A mirror is checked at most once per pass (pass.lossChecked).
func (s *Server) checkFederationMirrorLoss(ctx context.Context, js jetstream.JetStream, spec bus.FederationStreamSpec, pass *federationPass) error {
	if up, ok := pass.ready[spec.SourceRegion]; (ok && !up) || !federationOnce(pass.lossChecked, spec.Name) {
		return nil
	}
	logger := s.logger.With("source_region", spec.SourceRegion)
	readFailed := func(what string, err error) error {
		if federationNoAnswer(err) && what == "source" {
			pass.ready[spec.SourceRegion] = false
		}
		logger.Debug("federation: the loss check of the mirror can't read the "+what+", it waits for a later pass",
			"stream", spec.Name, "error", err)
		return nil
	}

	src, err := federationStreamInfo(ctx, js, spec.SourceRegion, spec.Name)
	if err != nil {
		return readFailed("source", err)
	}
	if src.State.NumSubjects > federationLossCheckMax {
		logger.Debug("federation: the source holds too many subjects for the loss check of its mirror, skipping it",
			"stream", spec.Name, "subjects", src.State.NumSubjects, "max", federationLossCheckMax)
		return nil
	}
	src, err = federationStreamInfo(ctx, js, spec.SourceRegion, spec.Name, jetstream.WithSubjectFilter(">"))
	if err != nil {
		return readFailed("source", err)
	}
	stream, err := js.Stream(ctx, spec.Name)
	if err != nil {
		return readFailed("mirror", err)
	}
	mirror, err := stream.Info(ctx, jetstream.WithSubjectFilter(">"))
	if err != nil {
		return readFailed("mirror", err)
	}
	if !federationMirrorOK(mirror, spec, s.config.Region) {
		return nil
	}

	missing, checked := federationMirrorLoss(src, mirror)
	if !checked {
		return nil
	}
	if !s.federation.health.loss(logger, spec.Name, missing, time.Now()) {
		return nil
	}
	if err := js.DeleteStream(ctx, spec.Name); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
		return fmt.Errorf("deleting the federation mirror %s to rebuild it: %w", spec.Name, err)
	}
	return s.createFederationMirror(ctx, js, spec, s.busReplicas(), mirror.Config.Metadata[bus.MetaFederationSourceGeneration])
}
