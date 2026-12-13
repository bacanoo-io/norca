// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs"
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
//     rebuilt at most once per federationHealInterval. Only a subject the
//     prune of the mirror's region keeps counts, and only when
//     federationLossPasses passes in a row find the same subjects missing.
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
	// accountOver is whether the account FEDERATION was last seen storing
	// more than its limit (account).
	accountOver bool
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

// federationLossPasses is the number of passes in a row that must find the
// same subjects of a mirror missing before the mirror is rebuilt.
const federationLossPasses = 2

// federationLossState is what the loss check saw of a mirror and did to it:
// the missing subjects the last pass found and the passes in a row that found
// the same ones, when it last rebuilt the mirror, the missing subjects it
// last logged, "" when the mirror was found complete since, and the objects
// it last kept the mirror for.
type federationLossState struct {
	seen   string
	passes int
	healed time.Time
	warned string
	// held names the objects for which the mirror was last kept from a
	// rebuild (lossHeld), "" when it was not.
	held string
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
// only then, and only after the lock of the health is released: account may
// read over the network (the caller reads the account at most once per
// pass). When the storage is within margin, the largest message, of the
// limit, the remedy is to raise bus.federation_max_bytes; otherwise to check
// the link and the source region.
func (h *federationHealth) mirror(logger log.Logger, info *jetstream.StreamInfo, account func() (*jetstream.AccountInfo, error), margin int64) {
	name := info.Config.Name
	var lag uint64
	var mirrorErr *jetstream.APIError
	if info.Mirror != nil {
		lag, mirrorErr = info.Mirror.Lag, info.Mirror.Error
	}
	prev, state := h.mirrorState(name, lag, mirrorErr, info.State.LastSeq)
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
	if mirrorErr != nil {
		logger.Warn("federation: the mirror reports an error", args...)
		return
	}
	logger.Warn("federation: the mirror makes no progress", args...)
}

// mirrorState counts, under the lock of the health, the passes of the mirror
// of stream name that saw it lag, and returns its state before this pass and
// after it (see mirror).
func (h *federationHealth) mirrorState(name string, lag uint64, mirrorErr *jetstream.APIError, lastSeq uint64) (prev, state string) {
	h.l.Lock()
	defer h.l.Unlock()

	m := h.mirrors[name]
	if m == nil {
		m = &federationMirrorState{state: federationHealthOK}
		h.mirrors[name] = m
	}
	switch {
	case lag == 0:
		m.same, m.moving = 0, 0
	case m.same > 0 && m.lastSeq == lastSeq:
		m.same++
		m.moving = 0
	case m.same > 0:
		m.same = 1
		m.moving++
	default:
		m.same = 1
	}
	m.lastSeq = lastSeq

	prev = m.state
	state = federationHealthOK
	switch {
	case mirrorErr != nil:
		state = "error:" + strconv.Itoa(int(mirrorErr.ErrorCode))
	case m.same >= federationStallPasses,
		prev == federationHealthStalled && lag > 0 && m.moving < federationStallPasses:
		state = federationHealthStalled
	}
	m.state = state
	return prev, state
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

// loss records the subjects the loss check of this pass found missing in the
// mirror of stream, none for a pass that found no loss or did not check, and
// reports whether the mirror may be rebuilt now. A loss counts only when
// federationLossPasses passes in a row found the same subjects missing: a
// pass with other missing subjects starts the count again, and a pass with
// none clears it. A loss that counts may rebuild the mirror unless it was
// rebuilt within federationHealInterval, by this health (rebuilt) or as the
// mirror records it (noteHeal). That answer is logged at Warn with the stream
// and the missing count (logger carries the source region); it records
// nothing, so a rebuild whose delete fails is tried again on the next pass
// that finds the loss. Only rebuilt, once the delete succeeded, starts the
// interval and the count again.
// Inside the interval nothing is rebuilt, and a loss is logged once at Warn:
// the first one that counts after the rebuild (the rebuild did not hold),
// then each change of the missing subjects. A pass with none clears what was
// logged, so the next loss is logged again.
func (h *federationHealth) loss(logger log.Logger, stream string, missing []string, now time.Time) bool {
	h.l.Lock()
	defer h.l.Unlock()

	l := h.losses[stream]
	if l == nil {
		l = &federationLossState{}
		h.losses[stream] = l
	}
	l.held = ""
	if len(missing) == 0 {
		l.seen, l.passes, l.warned = "", 0, ""
		return false
	}
	key := strings.Join(missing, "\n")
	if key == l.seen {
		l.passes++
	} else {
		l.seen, l.passes = key, 1
	}
	if l.passes < federationLossPasses {
		logger.Debug("federation: the mirror lacks messages its source holds, checking again on the next pass",
			"stream", stream, "missing", len(missing), "passes", l.passes)
		return false
	}
	if l.healed.IsZero() || now.Sub(l.healed) >= federationHealInterval {
		logger.Warn("federation: the mirror lacks messages its source holds, rebuilding it from the first sequence",
			"stream", stream, "missing", len(missing))
		return true
	}
	if l.warned != key {
		l.warned = key
		logger.Warn("federation: the mirror lacks messages its source holds; it was rebuilt within the heal interval, so it is kept as it is",
			"stream", stream, "missing", len(missing), "rebuilt", l.healed, "heal_interval", federationHealInterval,
			"next_rebuild_after", l.healed.Add(federationHealInterval))
		return false
	}
	logger.Debug("federation: the mirror still lacks messages its source holds", "stream", stream, "missing", len(missing))
	return false
}

// lossHeld records that the mirror of stream, which lacks missing messages
// its source holds, is not rebuilt, because it holds the objects only, which
// the region's prune keeps and its source holds no more
// (federationObjectsOnlyHere): a rebuild would drop them, and the object of
// current is whole on the mirror, so the region can apply the current version
// without one (federationCurrentDamaged). It is logged at Warn once per
// change of those objects, with what ends it (logger carries the source
// region). The next call of loss, for a pass that finds no loss or
// a loss that no such object stands against, clears it, so it is logged
// again when it comes back.
func (h *federationHealth) lossHeld(logger log.Logger, stream string, only []string, missing int) {
	h.l.Lock()
	defer h.l.Unlock()
	l := h.losses[stream]
	if l == nil {
		l = &federationLossState{}
		h.losses[stream] = l
	}
	key := strings.Join(only, "\n")
	if l.held == key {
		return
	}
	l.held = key
	logger.Warn("federation: the mirror lacks messages its source holds; it is kept as it is, "+
		"since a rebuild would drop a package object this region keeps and its source holds no more",
		"stream", stream, "missing", missing, "objects", only,
		"remedy", "apply the current version in this region: its pin then moves to an object the source holds, "+
			"and the mirror is rebuilt; publish a new version if the current one can't be applied here")
}

// rebuilt records that the mirror of stream was deleted at now to be rebuilt
// for a lost message, after loss allowed it and the delete succeeded: the
// heal interval runs from now, the count of passes starts again, and nothing
// is logged of the rebuilt mirror yet, so a loss found in it is logged.
func (h *federationHealth) rebuilt(stream string, now time.Time) {
	h.l.Lock()
	defer h.l.Unlock()
	l := h.losses[stream]
	if l == nil {
		l = &federationLossState{}
		h.losses[stream] = l
	}
	l.healed, l.warned, l.seen, l.passes, l.held = now, "", "", 0, ""
}

// healedWithin returns the time of the last rebuild of the mirror of stream
// that this health made or noted, while it is less than
// federationHealInterval before now, and the zero time otherwise. A mirror
// made again by a pass (ensureFederationMirror) records it, so a rebuild
// that deleted the mirror but could not make it again still keeps the
// interval for a leader that did not make it.
func (h *federationHealth) healedWithin(stream string, now time.Time) time.Time {
	h.l.Lock()
	defer h.l.Unlock()
	l := h.losses[stream]
	if l == nil || l.healed.IsZero() || l.healed.After(now) || now.Sub(l.healed) >= federationHealInterval {
		return time.Time{}
	}
	return l.healed
}

// noteHeal takes the time of the last rebuild of the mirror of stream that
// the mirror itself records (MetaFederationHealed), read in this pass: the
// heal interval of loss runs from the later of it and the rebuild this
// health made. So a leader that did not make the rebuild, after the
// leadership moved, keeps the interval too. A zero time, or one later than
// now (a clock ahead, a hand edit), is not used.
func (h *federationHealth) noteHeal(stream string, healed, now time.Time) {
	if healed.IsZero() || healed.After(now) {
		return
	}
	h.l.Lock()
	defer h.l.Unlock()
	l := h.losses[stream]
	if l == nil {
		l = &federationLossState{}
		h.losses[stream] = l
	}
	if healed.After(l.healed) {
		l.healed = healed
	}
}

// lossUnchecked starts the count of federationLossPasses again for every
// mirror whose loss this pass did not check (checked, pass.lossChecked), as
// a pass that finds no loss does: a pass that never reaches the check, for
// an error or a region not reachable before it, breaks the passes in a row.
func (h *federationHealth) lossUnchecked(checked map[string]bool) {
	h.l.Lock()
	defer h.l.Unlock()
	for name, l := range h.losses {
		if !checked[name] {
			l.seen, l.passes = "", 0
		}
	}
}

// reset forgets everything seen. A server that starts the loops of a leader
// resets its health: what it saw while it led before is stale, and the
// counts of passes in a row must start with its own passes. The time of the
// last rebuild of a mirror is kept on the mirror (noteHeal).
func (h *federationHealth) reset() {
	h.l.Lock()
	defer h.l.Unlock()
	clear(h.mirrors)
	clear(h.durables)
	clear(h.losses)
	h.accountOver = false
}

// account takes the info of the account FEDERATION, read once per pass
// (federationPass.accountInfo), and logs a change of whether its storage is
// above its limit (bus.federation_max_bytes): once at Warn on the way above,
// once at Info on the way back. A read that fails, or an account without a
// limit, changes nothing.
//
// NATS holds a mirror to the limit of its account only on a single server.
// In a clustered region it stores what a mirror receives past the limit:
// the replicated path of a mirror checks only the server's own JetStream
// limits, not the account's. The limit still stops the writes of clients,
// so the account can only grow past it through the mirrors, and this Warn is
// what tells. The bus sets no limit of its own on a mirror.
func (h *federationHealth) account(logger log.Logger, account func() (*jetstream.AccountInfo, error)) {
	acct, err := account()
	if err != nil {
		logger.Debug("federation: the account FEDERATION is not readable, its storage is checked on a later pass", "error", err)
		return
	}
	store, limit := acct.Store, acct.Limits.MaxStore
	if limit <= 0 {
		return
	}
	over := store > uint64(limit)
	h.l.Lock()
	defer h.l.Unlock()
	if over == h.accountOver {
		return
	}
	h.accountOver = over
	if over {
		logger.Warn("federation: the account FEDERATION stores more than its limit; NATS does not hold the mirrors of a clustered region to it",
			"account_store", store, "account_max_store", limit,
			"remedy", "raise bus.federation_max_bytes, or find the mirror that grows")
		return
	}
	logger.Info("federation: the account FEDERATION is within its limit again",
		"account_store", store, "account_max_store", limit)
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
// at most federationLossCheckMax subjects. missing lists, sorted, the
// subjects the source holds that the mirror lacks or holds fewer times. The
// count matters for the packages: every chunk of an object has the same
// subject, so a lost chunk shows only as a lower count. A mirror that holds
// more is fine: the source's deletes and purges are not mirrored.
func federationMirrorLoss(src, mirror *jetstream.StreamInfo) (missing []string, checked bool) {
	if mirror.State.LastSeq < src.State.LastSeq || src.State.NumSubjects > federationLossCheckMax {
		return nil, false
	}
	for subject, n := range src.State.Subjects {
		if mirror.State.Subjects[subject] < n {
			missing = append(missing, subject)
		}
	}
	slices.Sort(missing)
	return missing, true
}

// federationKeepView is what the loss check knows of the copy of the mirror's
// region beyond the source's subjects, read from that region.
type federationKeepView struct {
	// keep names the objects of fed-packages the prune of the region always
	// keeps: the one its key current names and its pins.
	keep []string
	// current names the object the key current of the region's copy of
	// fed-config names, "" for none.
	current string
	// nuids maps the name of each object of fed-packages whose meta the
	// mirror holds to the NUID that names the subject of its chunks.
	nuids map[string]string
	// invalid holds the history keys of fed-config whose value on the mirror
	// is no history entry.
	invalid map[string]bool
}

// federationObjectsOnlyHere returns the names, sorted, of the objects of
// fed-packages the region's prune always keeps (view.keep: its pins and the
// object its key current names) that the mirror holds and its source does
// not: the meta is on the mirror (mirrored, its subjects with their counts)
// and not on the source (src), or the source holds fewer chunks of it than
// the mirror. The origin prunes by its own pins, so it may have removed the
// object a region that is more than the kept versions behind still pins. A
// mirror made again holds only what its source holds, so those objects go
// with a rebuild.
func federationObjectsOnlyHere(src, mirrored map[string]uint64, view federationKeepView) []string {
	var only []string
	for _, name := range view.keep {
		meta := federationMetaSubject(name)
		if name == "" || mirrored[meta] == 0 {
			continue
		}
		var chunks string
		if nuid, ok := view.nuids[name]; ok {
			chunks = federationChunkSubject(nuid)
		}
		if src[meta] == 0 || chunks != "" && src[chunks] < mirrored[chunks] {
			only = append(only, name)
		}
	}
	slices.Sort(only)
	return slices.Compact(only)
}

// federationCurrentDamaged reports whether one of missing, the subjects a
// mirror of fed-packages lacks, belongs to the object the region's key
// current names (view.current): its meta, or a chunk under the NUID the meta
// on the mirror records. The region can't apply the current version from
// such a mirror, so its pin can't move by itself.
func federationCurrentDamaged(missing []string, view federationKeepView) bool {
	if view.current == "" {
		return false
	}
	meta := federationMetaSubject(view.current)
	var chunks string
	if nuid, ok := view.nuids[view.current]; ok {
		chunks = federationChunkSubject(nuid)
	}
	return slices.ContainsFunc(missing, func(subject string) bool {
		return subject == meta || chunks != "" && subject == chunks
	})
}

// federationLossKept returns the subjects of missing that the mirror of
// stream must hold, those its own region's prune keeps; a mirror lacks the
// others because its region pruned them, which is no loss. The mirrors of
// the capacity and registry streams are not pruned: every missing subject
// counts. For the copy of fed-config and of fed-packages, the versions are
// the history keys and objects of src, the subjects of the source, and the
// rule is the prune's own (federationPruned) with the region's view:
//
//   - fed-config: the history keys the rule removes do not count. current,
//     a key whose name does not parse, and one whose value on the mirror is
//     no history entry always count, since the prune keeps them.
//   - fed-packages: the meta of an object the rule removes does not count,
//     and nor do chunks unless they belong to a kept object whose meta the
//     mirror holds: the chunks of an object are named by a NUID that only
//     its meta records. A kept object whose meta the mirror lacks counts by
//     its meta. A meta whose name does not decode or parse always counts.
func federationLossKept(stream string, src map[string]uint64, missing []string, view federationKeepView) []string {
	var removed []federationVersion
	switch stream {
	case bus.FederationConfigStream:
		removed = federationPruned(federationHistoryVersions(src, view.invalid), nil)
	case bus.FederationPackagesStream:
		removed = federationPruned(federationObjectVersions(src), view.keep)
	default:
		return missing
	}
	pruned := make(map[string]bool, len(removed))
	for _, v := range removed {
		pruned[v.name] = true
	}

	chunks := map[string]bool{}
	for name, nuid := range view.nuids {
		if !pruned[name] {
			chunks[federationChunkSubject(nuid)] = true
		}
	}
	var kept []string
	for _, subject := range missing {
		switch {
		case stream == bus.FederationConfigStream:
			if pruned[strings.TrimPrefix(subject, federationKeyPrefix)] {
				continue
			}
		case strings.HasPrefix(subject, federationChunkPrefix):
			if !chunks[subject] {
				continue
			}
		case strings.HasPrefix(subject, federationMetaPrefix):
			if name, ok := federationMetaName(subject); ok && pruned[name] {
				continue
			}
		}
		kept = append(kept, subject)
	}
	return kept
}

// federationHistoryVersions returns the history keys of fed-config among the
// subjects that the prune orders: those whose name parses and whose value is
// not in invalid.
func federationHistoryVersions(subjects map[string]uint64, invalid map[string]bool) []federationVersion {
	var versions []federationVersion
	for subject := range subjects {
		key, ok := strings.CutPrefix(subject, federationKeyPrefix)
		if !ok || invalid[key] {
			continue
		}
		epoch, version, err := structs.ParseFederationHistoryKey(key)
		if err != nil {
			continue
		}
		versions = append(versions, federationVersion{name: key, pointer: structs.FederationPointer{Epoch: epoch, Version: version}})
	}
	return versions
}

// federationObjectVersions returns the objects of fed-packages whose meta is
// among the subjects and whose name parses: those the prune orders.
func federationObjectVersions(subjects map[string]uint64) []federationVersion {
	var versions []federationVersion
	for subject := range subjects {
		name, ok := federationMetaName(subject)
		if !ok {
			continue
		}
		epoch, version, _, err := structs.ParseFederationObjectName(name)
		if err != nil {
			continue
		}
		versions = append(versions, federationVersion{name: name, pointer: structs.FederationPointer{Epoch: epoch, Version: version}})
	}
	return versions
}

// federationMetaName returns the object name a meta subject of fed-packages
// encodes, and false for any other subject.
func federationMetaName(subject string) (string, bool) {
	encoded, ok := strings.CutPrefix(subject, federationMetaPrefix)
	if !ok {
		return "", false
	}
	name, err := base64.URLEncoding.DecodeString(encoded)
	if err != nil {
		return "", false
	}
	return string(name), true
}

// federationKeepViewOf reads from this region what federationLossKept needs
// of the mirror named mirrorName, stream, whose subjects with their counts are
// mirrored: the region's pins and the object its key current names, the
// NUIDs of the objects whose meta the mirror holds, and the history keys
// whose value on the mirror is no history entry. Only the copies of
// fed-config and fed-packages need it.
func (s *Server) federationKeepViewOf(ctx context.Context, js jetstream.JetStream, mirrorName string, stream jetstream.Stream, mirrored map[string]uint64) (federationKeepView, error) {
	var view federationKeepView
	switch mirrorName {
	case bus.FederationConfigStream:
		view.invalid = map[string]bool{}
		for subject := range mirrored {
			key, ok := strings.CutPrefix(subject, federationKeyPrefix)
			if !ok || key == structs.FederationCurrentKey || key == structs.FederationLineageKey {
				continue
			}
			msg, err := stream.GetLastMsgForSubject(ctx, subject)
			if errors.Is(err, jetstream.ErrMsgNotFound) {
				continue
			}
			if err != nil {
				return view, fmt.Errorf("reading the history key %s: %w", key, err)
			}
			if validFederationHistoryEntry(msg.Data) != nil {
				view.invalid[key] = true
			}
		}
	case bus.FederationPackagesStream:
		pins, err := s.federationPins.PinnedFederationObjects(ctx)
		if err != nil {
			return view, fmt.Errorf("reading the pinned federation objects: %w", err)
		}
		view.keep = slices.Clone(pins)
		configStream, err := js.Stream(ctx, bus.FederationConfigStream)
		switch {
		case errors.Is(err, jetstream.ErrStreamNotFound):
		case err != nil:
			return view, fmt.Errorf("reading the stream %s: %w", bus.FederationConfigStream, err)
		default:
			current, err := currentFederationObject(ctx, configStream)
			if err != nil {
				return view, err
			}
			view.keep = append(view.keep, current)
			view.current = current
		}
		view.nuids = map[string]string{}
		for subject := range mirrored {
			name, ok := federationMetaName(subject)
			if !ok {
				continue
			}
			msg, err := stream.GetLastMsgForSubject(ctx, subject)
			if errors.Is(err, jetstream.ErrMsgNotFound) {
				continue
			}
			if err != nil {
				return view, fmt.Errorf("reading the meta of the object %s: %w", name, err)
			}
			var info jetstream.ObjectInfo
			if err := json.Unmarshal(msg.Data, &info); err != nil || info.NUID == "" {
				continue
			}
			view.nuids[name] = info.NUID
		}
	}
	return view, nil
}

// checkFederationMirrorLoss finds and heals a mirror of spec that lost a
// message its source still holds. NATS's own setup of a mirror resets its
// durable to the ack floor, and a clustered mirror may acknowledge ahead of
// what it stored, so a mirror can skip a message: neither can always be
// prevented, so the loss is found and healed.
//
// It reads the source over the links (federationSourceSubjects): first
// without subjects, and skips the check at debug level when the source holds
// more than federationLossCheckMax subjects; then with the count of every
// subject, from the same stream handle.
// It then reads the mirror the same way (federationMirrorLoss). Two rules
// keep a mirror that lost nothing from being rebuilt:
//
//   - Only the subjects the mirror's own region keeps count: the prune of
//     each region removes the old versions of the config and the packages
//     from its own copy, so a mirror whose region pruned first lacks
//     versions its source still holds. federationLossKept drops the missing
//     subjects that the region's prune removes, by the same rule and with
//     the region's pins and current object (federationKeepViewOf).
//   - The same subjects must be found missing in federationLossPasses passes
//     in a row (federationHealth.loss); a pass that finds none, or does not
//     check, starts the count again.
//
// A mirror of the packages that holds an object its region keeps (a pin, the
// object of current) while its source holds it no more is not rebuilt, since
// the rebuild would drop that object (federationObjectsOnlyHere): the loss is
// logged once (federationHealth.lossHeld) and stays until the region has
// applied a version whose object the source holds. That holds only while the
// region can apply the current version from the mirror as it is. When the
// mirror lacks a message of the object of current
// (federationCurrentDamaged), the region's pin can't move by itself, so the
// mirror is rebuilt all the same and the objects the rebuild drops are logged
// at Warn.
//
// A mirror with a lost message is rebuilt (deleted, then made again from the
// first sequence by createFederationMirror, with the replicas it is given and
// the generation it recorded) when federationHealth.loss allows it, at most
// once per federationHealInterval. The rebuild is recorded
// (federationHealth.rebuilt) only once the delete succeeded: a delete that
// fails is returned and records nothing, so the next pass that finds the loss
// tries again. The rebuilt mirror records the time of
// the rebuild (MetaFederationHealed), and the check reads it back from the
// mirror (federationHealth.noteHeal), so a leader that did not make the
// rebuild keeps the interval too.
//
// The rebuild is the only delete of a mirror that the reconcile starts by
// itself, so it rests only on successful reads: any read that fails, or a
// region that does not answer, returns without acting, and a region that
// does not answer is not read again in the pass. A region already found not
// reachable in the pass is not read, and the stream must be a mirror of spec.
// A mirror is checked at most once per pass (pass.lossChecked).
func (s *Server) checkFederationMirrorLoss(ctx context.Context, js jetstream.JetStream, spec bus.FederationStreamSpec, replicas int, pass *federationPass) error {
	if !federationOnce(pass.lossChecked, spec.Name) {
		return nil
	}
	logger := s.logger.With("source_region", spec.SourceRegion)
	// A pass that confirms no loss starts the count of federationHealth.loss
	// again.
	var missing []string
	defer func() {
		if len(missing) == 0 {
			s.federation.health.loss(logger, spec.Name, nil, time.Now())
		}
	}()
	if up, ok := pass.ready[spec.SourceRegion]; ok && !up {
		return nil
	}
	readFailed := func(what string, err error) error {
		if federationNoAnswer(err) && what == "source" {
			pass.ready[spec.SourceRegion] = false
		}
		logger.Debug("federation: the loss check of the mirror can't read a stream, it waits for a later pass",
			"stream", spec.Name, "side", what, "error", err)
		return nil
	}

	src, checked, err := federationSourceSubjects(ctx, js, spec, logger)
	if err != nil {
		return readFailed("source", err)
	}
	if !checked {
		return nil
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

	found, checked := federationMirrorLoss(src, mirror)
	if !checked || len(found) == 0 {
		return nil
	}
	view, err := s.federationKeepViewOf(ctx, js, spec.Name, stream, mirror.State.Subjects)
	if err != nil {
		return readFailed("mirror", err)
	}
	missing = federationLossKept(spec.Name, src.State.Subjects, found, view)
	if len(missing) == 0 {
		return nil
	}
	// A rebuild gives the mirror only what its source holds: it must not
	// cost the region the object it applied and may heal from, as long as
	// the region can apply the current version from the mirror as it is.
	// When the object of current is what the mirror lacks, the region can't:
	// its pin would stay where it is and the mirror damaged until a later
	// version arrives whole, so the rebuild goes ahead and says what it
	// drops.
	var only []string
	if spec.Name == bus.FederationPackagesStream {
		only = federationObjectsOnlyHere(src.State.Subjects, mirror.State.Subjects, view)
		if len(only) > 0 && !federationCurrentDamaged(missing, view) {
			s.federation.health.lossHeld(logger, spec.Name, only, len(missing))
			return nil
		}
	}
	now := time.Now()
	s.federation.health.noteHeal(spec.Name, federationHealedAt(logger, mirror), now)
	if !s.federation.health.loss(logger, spec.Name, missing, now) {
		return nil
	}
	if len(only) > 0 {
		logger.Warn("federation: the rebuild drops a package object this region keeps and its source holds no more: "+
			"the mirror lacks messages of the current version, which this region can apply only from a rebuilt mirror",
			"stream", spec.Name, "objects", only,
			"remedy", "the heal of drift can't apply a dropped object again: apply the current version in this region, "+
				"which moves its pin; publish a new version if the current one can't be applied here")
	}
	if err := js.DeleteStream(ctx, spec.Name); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
		return fmt.Errorf("deleting the federation mirror %s to rebuild it, the next pass tries again: %w", spec.Name, err)
	}
	s.federation.health.rebuilt(spec.Name, now)
	return s.createFederationMirror(ctx, js, spec, replicas, mirror.Config.Metadata[bus.MetaFederationSourceGeneration], now, pass)
}

// federationSourceSubjects reads the source of spec over the links for the
// loss check, in two requests within federationProbeTimeout each: the info
// without subjects (federationRemoteStream), and, from the same handle, the
// info with the count of every subject. A source of more than
// federationLossCheckMax subjects is not read the second time: checked is
// false, logged at debug level.
func federationSourceSubjects(ctx context.Context, js jetstream.JetStream, spec bus.FederationStreamSpec, logger log.Logger) (src *jetstream.StreamInfo, checked bool, err error) {
	readCtx, cancel := context.WithTimeout(ctx, federationProbeTimeout)
	defer cancel()
	st, err := federationRemoteStream(readCtx, js, spec.SourceRegion, spec.Name)
	if err != nil {
		return nil, false, err
	}
	if n := st.CachedInfo().State.NumSubjects; n > federationLossCheckMax {
		logger.Debug("federation: the source holds too many subjects for the loss check of its mirror, skipping it",
			"stream", spec.Name, "subjects", n, "max", federationLossCheckMax)
		return nil, false, nil
	}
	subjectsCtx, cancel := context.WithTimeout(ctx, federationProbeTimeout)
	defer cancel()
	src, err = st.Info(subjectsCtx, jetstream.WithSubjectFilter(">"))
	if err != nil {
		return nil, false, fmt.Errorf("reading the stream %s of the region %s: %w", spec.Name, spec.SourceRegion, err)
	}
	return src, true, nil
}

// federationHealedAt returns the time of the last rebuild of a mirror for a
// lost message, as the mirror records it (MetaFederationHealed), or the zero
// time when it records none. A value that does not parse is logged at debug
// level and counts as none.
func federationHealedAt(logger log.Logger, info *jetstream.StreamInfo) time.Time {
	v := info.Config.Metadata[bus.MetaFederationHealed]
	if v == "" {
		return time.Time{}
	}
	at, err := time.Parse(time.RFC3339, v)
	if err != nil {
		logger.Debug("federation: the time of the last rebuild the mirror records does not parse, it is not used",
			"stream", info.Config.Name, "value", v, "error", err)
		return time.Time{}
	}
	return at
}
