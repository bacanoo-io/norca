// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	log "github.com/hashicorp/go-hclog"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// federationReconcileDefault is the period of the reconcile loop when
// Config.FederationReconcileInterval is zero.
const federationReconcileDefault = 30 * time.Second

// errFederationMirror reports a stream that is a mirror where the region
// should hold the source. Turning a mirror into a source is the promotion.
var errFederationMirror = errors.New("the stream is a mirror")

// federationInterval returns the configured period of a loop, or def when it
// is zero. A loop reads it once when it starts.
func federationInterval(configured, def time.Duration) time.Duration {
	if configured > 0 {
		return configured
	}
	return def
}

// federationLeader runs the federation loops of the Raft leader until stopCh
// closes or the server shuts down. It returns at once on a server without the
// bus or without the federation block (adding the block needs a restart).
//
// It resets the health of the mirrors and durables first
// (federationHealth.reset): what this server saw while it led before is
// stale, and the counts of passes in a row start with this leadership. The
// reconcile loop itself is restarted after an error, within the leadership,
// and keeps the counts.
//
// Beside the reconcile and the pruning, the leader watches the key current of
// the region's copy of fed-config and emits FederationPointerChanged when its
// pair changes (federationPointerWatch). The watch keeps the last pair for
// the leadership only.
func (s *Server) federationLeader(stopCh chan struct{}) {
	s.federation.health.reset()
	if s.bus == nil || s.federationConfig() == nil || s.config.federationLoopsOff {
		return
	}
	ctx, cancel := context.WithCancel(s.shutdownCtx)
	defer cancel()
	go func() {
		select {
		case <-stopCh:
		case <-ctx.Done():
		}
		cancel()
	}()

	var loops sync.WaitGroup
	defer loops.Wait()
	loops.Go(func() {
		s.busRetryLoopConn(ctx, "pruning the federation packages", s.bus.ConnectFederation, s.pruneFederationLoop)
	})
	watch := &federationPointerWatch{s: s}
	loops.Go(func() {
		s.busRetryLoopConn(ctx, "watching the federation pointer", s.bus.ConnectFederation, watch.run)
	})
	s.busRetryLoopConn(ctx, "keeping the federation streams", s.bus.ConnectFederation, s.reconcileFederationLoop)
}

// reconcileFederationLoop reconciles the federation streams now, when the
// reconcile signal arrives, and every FederationReconcileInterval. An error
// ends it; the retry loop around it starts it again after a backoff.
func (s *Server) reconcileFederationLoop(ctx context.Context, js jetstream.JetStream) error {
	interval := federationInterval(s.config.FederationReconcileInterval, federationReconcileDefault)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		err := s.reconcileFederation(ctx, js, s.federationConfig())
		s.federation.passes.Add(1)
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-s.federation.reconcile:
		case <-ticker.C:
		}
	}
}

// reconcileFederation keeps the FEDERATION streams of this region in line
// with the federation block, all with the replicas of the bus.
//
// The streams this region is the source of exist: the object store of the
// packages and the bucket of the config when the region is the origin, the
// capacity and registry stream of the region always. In the origin, a mirror
// of the packages or the config is promoted (ensureFederationOriginStream),
// the packages first, and a config that is a source already gets an epoch
// above every epoch the listed regions report when the region takes the
// origin back (raiseFederationEpochIfBack); once both are sources, every pass
// finishes a promotion that a crash interrupted, or a raise
// (finishFederationPromotion). A capacity or registry stream of the region
// that is a mirror is left alone and logged.
//
// Every other stream of the list is a mirror of the stream of its source's
// region (ensureFederationMirror): in a spoke the packages and the config of
// the origin, in every region the capacity and registry streams of every
// other region of the list. A capacity or registry mirror of a region the
// list no longer names is deleted. Only the block decides: a region that is
// down, or gone from Serf, keeps its mirrors.
//
// The capacity and registry sources carry a generation, and their mirrors
// record it; a mirror whose source answers with another generation, a source
// made again, is made again (keepFederationMirror).
//
// The capacity source of the region carries the epoch recorded on its
// KV_fed-config and the version of its pointer while that stream is a source,
// the version only while the region holds the object of that pointer, and
// always the lineage of that copy (syncFederationCapacityMeta): an old
// origin reads them to tell that the new origin holds a copy of its config,
// has promoted it and caught up with its own version, and an origin taking
// the role back to tell which epochs to raise above. A source of the config
// whose pointer names an object the region lacks is logged once per object
// (noteFederationObjectLacking).
//
// Every stream the region is the source of, whatever the block names as the
// origin, holds one durable per other listed region, which that region's
// mirror follows (keepFederationDurables). The durables follow the region
// list only, and the source owns their configuration. A move of a
// single-server store carries no consumers over; the next pass makes them
// again.
//
// The health of the mirrors and durables is logged once per change of state
// (federationHealth): a mirror in error or stalled, a durable without
// progress, and the account FEDERATION above its limit. A mirror that lost a
// message its source still holds is rebuilt, at most once per
// federationHealInterval (checkFederationMirrorLoss).
//
// Known limits of the links:
//
//   - The answers of the reads and resets come back on _R_ subjects, which
//     the links carry for every region. A spoke can read an answer that
//     passes the hub on its way to another spoke: stream and consumer
//     information it could request itself. It cannot forge one: the random
//     reply token is visible only after the real answer has passed, and the
//     response import of the token is used once.
//   - The hub region is a trusted transit: the traffic between two spokes
//     passes the account FEDLINK of the hub, where it could be read or
//     forged. A tree of links makes this unavoidable.
//   - The bus does not hold the mirrors of a clustered region to
//     bus.federation_max_bytes: NATS checks the account's limit for a
//     mirror only on a single server. The account can grow past the limit
//     there, which is logged at Warn (federationHealth.account).
//
// Nothing is done while the FEDERATION streams of this server's standalone
// store are still to be carried over (federationCarryPending); the carry-over
// wakes the loop once they are.
func (s *Server) reconcileFederation(ctx context.Context, js jetstream.JetStream, cfg *config.FederationConfig) error {
	if cfg == nil {
		return nil
	}
	if s.federationCarryPending() {
		s.logger.Debug("federation: the streams of the standalone bus are not carried over yet, the reconcile waits")
		return nil
	}
	region := s.config.Region
	replicas := s.busReplicas()
	specs := bus.FederationStreamSpecs(cfg.Origin, cfg.Regions)
	pass := s.newFederationPass(js)

	var errs []error
	// The config is promoted only after the packages, and the promotion is
	// finished only once both are sources.
	var originErr error
	for _, spec := range specs {
		switch {
		case spec.SourceRegion != region:
			if err := s.ensureFederationMirror(ctx, js, spec, replicas, pass); err != nil {
				errs = append(errs, err)
			}
		case isFederationOriginStream(spec.Name):
			if originErr == nil {
				originErr = s.ensureFederationOriginStream(ctx, js, cfg, spec, replicas, pass)
			}
		default:
			_, err := ensureFederationSource(ctx, js, spec, replicas, s.logger)
			switch {
			case errors.Is(err, errFederationMirror):
				s.logger.Warn("federation: the stream of the region is a mirror, leaving it", "stream", spec.Name)
			case err != nil:
				errs = append(errs, err)
			}
		}
	}
	if err := s.keepFederationDurables(ctx, js, region, cfg.Regions); err != nil {
		errs = append(errs, err)
	}
	if region == cfg.Origin {
		if originErr == nil {
			originErr = s.finishFederationPromotion(ctx, js, region)
		}
		errs = append(errs, originErr)
	}
	lacking, err := syncFederationCapacityMeta(ctx, js, region, cfg.Origin)
	if err != nil {
		errs = append(errs, err)
	} else {
		s.noteFederationObjectLacking(lacking)
	}
	if err := s.deleteDroppedFederationMirrors(ctx, js, specs); err != nil {
		errs = append(errs, err)
	}
	s.federation.health.account(s.logger, pass.accountInfo(ctx))
	s.forgetFederationHealth(region, cfg.Regions, specs, pass)
	// A pass the gate of an old origin's sources (oldOriginMayDiscard) gave
	// no answer, mostly one without an old origin, forgets what the new
	// origin answered last: a region that is an old origin again later logs
	// the answer it gets then, even one it logged before.
	if pass.discardOld == nil {
		s.federation.oldOriginState.Store(nil)
	}
	return errors.Join(errs...)
}

// federationDurableStreams are the streams region can be the source of: the
// packages, the config, and its own capacity and registry.
func federationDurableStreams(region string) []string {
	return []string{
		bus.FederationPackagesStream,
		bus.FederationConfigStream,
		bus.FederationCapacityStream(region),
		bus.FederationRegistryStream(region),
	}
}

// keepFederationDurables keeps the durables (ensureFederationDurables) on the
// streams region can be the source of (federationDurableStreams). Each stream
// is read first; one that is missing, or a mirror, is skipped. So an old
// origin that keeps its sources keeps their durables, and a stream promoted in
// this pass gets its durables in it. The health of every durable it holds
// after the pass is then taken (federationHealth.durable): a durable without
// progress is logged once, and kept.
func (s *Server) keepFederationDurables(ctx context.Context, js jetstream.JetStream, region string, regions []string) error {
	dstOf := make(map[string]string, len(regions))
	for _, dst := range regions {
		dstOf[bus.FederationMirrorConsumer(region, dst)] = dst
	}
	var errs []error
	for _, name := range federationDurableStreams(region) {
		stream, err := js.Stream(ctx, name)
		switch {
		case errors.Is(err, jetstream.ErrStreamNotFound):
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("reading the federation stream %s: %w", name, err))
			continue
		case stream.CachedInfo().Config.Mirror != nil:
			continue
		}
		infos, err := s.ensureFederationDurables(ctx, js, name, region, regions)
		if err != nil {
			errs = append(errs, err)
		}
		for _, info := range infos {
			s.federation.health.durable(s.logger, name, dstOf[info.Name], info)
		}
	}
	return errors.Join(errs...)
}

// forgetFederationHealth drops the health states (federationHealth.forget) of
// the mirrors and durables that the federation of the region list no longer
// has: a mirror of every stream of specs that another region is the source
// of, and a durable of every other region on every stream this region can be
// the source of. It ends a pass: the loss count of every mirror the pass did
// not check (pass.lossChecked) starts again (federationHealth.lossUnchecked).
func (s *Server) forgetFederationHealth(region string, regions []string, specs []bus.FederationStreamSpec, pass *federationPass) {
	s.federation.health.lossUnchecked(pass.lossChecked)
	mirrors := map[string]bool{}
	for _, spec := range specs {
		if spec.SourceRegion != region {
			mirrors[spec.Name] = true
		}
	}
	durables := map[string]bool{}
	for _, name := range federationDurableStreams(region) {
		for _, dst := range regions {
			if dst != region {
				durables[name+"/"+bus.FederationMirrorConsumer(region, dst)] = true
			}
		}
	}
	s.federation.health.forget(mirrors, durables)
}

// ensureFederationDurables keeps the durables on the source stream of region
// src: one durable FederationMirrorConsumer(src, d) for every other region d
// of regions, which the mirror of the stream in d follows. It returns the
// infos of the wanted durables it holds after the pass.
//
// The durables follow the region list only. One is made for each listed
// region, and deleted only when its region has left the list: never because
// the region is down, a request failed, or the durable makes no progress. A
// consumer is the reconcile's when its name starts with
// FederationMirrorConsumer(src, "") and is not the durable of a pair of
// listed regions whose source is another region: a region named src_x has
// durables with the same prefix. Names are matched by that prefix and
// compared whole against the durables of the listed pairs; they are never
// split into regions. Every other consumer is left alone.
//
// The source owns the configuration of its durables
// (FederationDurableConfig). A durable that differs in an owned field
// (FederationDurableDiff) is updated in place when the server takes the
// update; when the server refuses the change itself (federationUpdateRefused),
// the durable is deleted and made again in the same pass. The mirror then sets
// its position itself, by a reset, so a durable made again loses nothing the
// mirror needs. Any other failed update (no answer, an outage, a lack of
// resources) deletes nothing; the next pass tries again.
//
// The consumers are listed once. If the listing fails, nothing is created,
// updated or deleted. Each change is logged once at Info, with the stream, the
// consumer and what differed.
func (s *Server) ensureFederationDurables(ctx context.Context, js jetstream.JetStream, stream, src string, regions []string) ([]*jetstream.ConsumerInfo, error) {
	st, err := js.Stream(ctx, stream)
	if err != nil {
		return nil, fmt.Errorf("reading the federation stream %s: %w", stream, err)
	}
	have := map[string]*jetstream.ConsumerInfo{}
	lister := st.ListConsumers(ctx)
	for info := range lister.Info() {
		have[info.Name] = info
	}
	if err := lister.Err(); err != nil {
		return nil, fmt.Errorf("listing the consumers of the federation stream %s: %w", stream, err)
	}

	dsts := slices.Clone(regions)
	slices.Sort(dsts)
	dsts = slices.Compact(dsts)
	wanted := make(map[string]bool, len(dsts))
	var infos []*jetstream.ConsumerInfo
	var errs []error
	for _, dst := range dsts {
		if dst == src {
			continue
		}
		want := bus.FederationDurableConfig(src, dst, stream)
		wanted[want.Durable] = true
		info, err := s.ensureFederationDurable(ctx, js, stream, want, have[want.Durable])
		if err != nil {
			errs = append(errs, err)
			continue
		}
		infos = append(infos, info)
	}

	// A region whose name starts with src and an underscore (src_x) has
	// durables with the prefix of src's: those of its listed pairs are not
	// src's.
	others := map[string]bool{}
	for _, other := range dsts {
		for _, dst := range dsts {
			if other != src && dst != other {
				others[bus.FederationMirrorConsumer(other, dst)] = true
			}
		}
	}
	prefix := bus.FederationMirrorConsumer(src, "")
	for _, name := range slices.Sorted(maps.Keys(have)) {
		if wanted[name] || others[name] || !strings.HasPrefix(name, prefix) {
			continue
		}
		err := js.DeleteConsumer(ctx, stream, name)
		switch {
		case errors.Is(err, jetstream.ErrConsumerNotFound):
			// Gone meanwhile: nothing was deleted here.
		case err != nil:
			errs = append(errs, fmt.Errorf("deleting the durable %s of the federation stream %s: %w", name, stream, err))
		default:
			s.logger.Info("federation: deleted the durable of a region no longer in the list",
				"stream", stream, "consumer", name)
		}
	}
	return infos, errors.Join(errs...)
}

// ensureFederationDurable makes the durable want on stream when have, its
// listed info, is nil; updates it when it differs in an owned field; and
// deletes and makes it again when the server refuses the update. It returns
// the info of the durable as it is now.
func (s *Server) ensureFederationDurable(ctx context.Context, js jetstream.JetStream, stream string, want jetstream.ConsumerConfig, have *jetstream.ConsumerInfo) (*jetstream.ConsumerInfo, error) {
	if have == nil {
		consumer, err := js.CreatePushConsumer(ctx, stream, want)
		if err != nil {
			return nil, fmt.Errorf("creating the durable %s of the federation stream %s: %w", want.Durable, stream, err)
		}
		s.logger.Info("federation: created the durable of a region", "stream", stream, "consumer", want.Durable)
		return consumer.CachedInfo(), nil
	}
	diff := bus.FederationDurableDiff(have.Config, want)
	if len(diff) == 0 {
		return have, nil
	}

	consumer, err := js.UpdatePushConsumer(ctx, stream, want)
	if err == nil {
		s.logger.Info("federation: updated the durable", "stream", stream, "consumer", want.Durable, "differs", diff)
		return consumer.CachedInfo(), nil
	}
	if !federationUpdateRefused(err) {
		return nil, fmt.Errorf("updating the durable %s of the federation stream %s: %w", want.Durable, stream, err)
	}
	if err := js.DeleteConsumer(ctx, stream, want.Durable); err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) {
		return nil, fmt.Errorf("deleting the durable %s of the federation stream %s, whose update was refused: %w", want.Durable, stream, err)
	}
	// Logged before the create, so a create that fails leaves a record of
	// the delete.
	s.logger.Info("federation: deleted the durable, the server refused the update; making it again",
		"stream", stream, "consumer", want.Durable, "differs", diff, "update_error", err)
	consumer, err = js.CreatePushConsumer(ctx, stream, want)
	if err != nil {
		return nil, fmt.Errorf("creating again the durable %s of the federation stream %s: %w", want.Durable, stream, err)
	}
	s.logger.Debug("federation: made the durable again", "stream", stream, "consumer", want.Durable)
	return consumer.CachedInfo(), nil
}

// federationUpdateRefused reports whether err is the server refusing an
// update of a durable for its configuration, which a delete and a new create
// get past. Only two answers are such a refusal:
//
//   - 10013, the name is in use: the old deliver subject is still bound, e.g.
//     by a stuck old mirror;
//   - 10012 with a text that says a field can not be updated: the server's
//     check of an updated consumer configuration. The server also answers
//     10012 for a consumer that closed meanwhile and for a store it could not
//     make, which are no refusal, so the text is checked too.
//
// Every other error (no answer, a timeout, JetStream unavailable, a consumer
// offline, insufficient resources, a missing stream) is no refusal: the
// durable is then never deleted, and the next pass tries again.
func federationUpdateRefused(err error) bool {
	var answer *jetstream.APIError
	if !errors.As(err, &answer) {
		return false
	}
	switch answer.ErrorCode {
	case jetstream.JSErrCodeConsumerNameExists:
		return true
	case jetstream.JSErrCodeConsumerCreate:
		return strings.Contains(answer.Description, "can not be updated") ||
			strings.Contains(answer.Description, "can not update")
	default:
		return false
	}
}

// federationPass is what one pass of the reconcile learns about the other
// regions: whether the sources of each are reachable. A region is probed once
// per pass, and only for a mirror to be made; a region that gives no answer to
// a read of a source's generation is taken as not reachable for the rest of
// the pass, so a region that stalls costs one federationProbeTimeout per pass,
// not one per stream. It is used by one goroutine.
type federationPass struct {
	js     jetstream.JetStream
	logger log.Logger
	ready  map[string]bool

	// readGeneration reads the generation of a source:
	// federationSourceGeneration, replaced by tests that count the reads.
	readGeneration func(context.Context, jetstream.JetStream, bus.FederationStreamSpec) (string, error)

	// resetDurable resets the durable of a mirror in its source's region to a
	// sequence: resetFederationDurable, replaced by tests that record the
	// resets.
	resetDurable func(context.Context, jetstream.JetStream, bus.FederationStreamSpec, string, uint64) error

	// discardOld is the answer of the gate of an old origin's sources in
	// this pass (oldOriginMayDiscard), nil until it is asked.
	discardOld *bool

	// reset and lossChecked name the mirrors whose durable was reset on an
	// error (resetFederationMirrorOnError), and whose loss was checked
	// (checkFederationMirrorLoss), in this pass: each at most once per
	// mirror and pass.
	reset       map[string]bool
	lossChecked map[string]bool

	// account is the info of the account FEDERATION, read at most once per
	// pass (accountInfo), and accountErr the error of that read.
	account     *jetstream.AccountInfo
	accountErr  error
	accountRead bool
}

// newFederationPass starts what one pass of the reconcile learns.
func (s *Server) newFederationPass(js jetstream.JetStream) *federationPass {
	return &federationPass{
		js:             js,
		logger:         s.logger,
		ready:          map[string]bool{},
		readGeneration: federationSourceGeneration,
		resetDurable:   resetFederationDurable,
		reset:          map[string]bool{},
		lossChecked:    map[string]bool{},
	}
}

// accountInfo returns a reader of the info of the account FEDERATION that
// reads it at most once in the pass, on its first call.
func (p *federationPass) accountInfo(ctx context.Context) func() (*jetstream.AccountInfo, error) {
	return func() (*jetstream.AccountInfo, error) {
		if !p.accountRead {
			p.accountRead = true
			p.account, p.accountErr = p.js.AccountInfo(ctx)
		}
		return p.account, p.accountErr
	}
}

// federationOnce reports whether name is not in seen yet, and adds it: the
// memo of the steps run at most once per mirror and pass.
func federationOnce(seen map[string]bool, name string) bool {
	if seen[name] {
		return false
	}
	seen[name] = true
	return true
}

// sourceReady is the gate of the mirrors of the region's streams: whether
// its sources are reachable (federationProbeRegion), probed once per pass.
func (p *federationPass) sourceReady(ctx context.Context, region string) bool {
	up, ok := p.ready[region]
	if ok {
		return up
	}
	err := federationProbeRegion(ctx, p.js, region)
	up = err == nil
	p.ready[region] = up
	if !up {
		p.logger.Debug("federation: the sources of the region are not reachable yet, its mirrors wait",
			"region", region, "error", err)
	}
	return up
}

// sourceGeneration returns the generation of the source of spec, a capacity
// or registry stream of another region (federationSourceGeneration), or ""
// when it can't tell: the source is not reachable, not found, or has no
// generation. Why is logged at debug level; the next pass reads it again. A
// read that gets no answer of the region's JetStream API (no responders, a
// timeout) marks the region not reachable for the rest of the pass: its
// other source is not read, and no mirror of it is made.
func (p *federationPass) sourceGeneration(ctx context.Context, spec bus.FederationStreamSpec) string {
	if up, ok := p.ready[spec.SourceRegion]; ok && !up {
		return ""
	}
	generation, err := p.readGeneration(ctx, p.js, spec)
	switch {
	case federationNoAnswer(err):
		p.ready[spec.SourceRegion] = false
		p.logger.Debug("federation: the region gave no answer, its mirrors stay as they are in this pass",
			"stream", spec.Name, "source_region", spec.SourceRegion, "error", err)
	case err != nil:
		p.logger.Debug("federation: the generation of the source is not readable, the mirror stays as it is",
			"stream", spec.Name, "source_region", spec.SourceRegion, "error", err)
	case generation == "":
		p.logger.Debug("federation: the source has no generation yet, the mirror stays as it is",
			"stream", spec.Name, "source_region", spec.SourceRegion)
	}
	return generation
}

// isFederationOriginStream reports whether the stream is one the origin is
// the source of: the packages or the config.
func isFederationOriginStream(name string) bool {
	return name == bus.FederationPackagesStream || name == bus.FederationConfigStream
}

// ensureFederationSource creates the source stream of spec when it is
// missing, and sets its replicas when they differ. A stream that is a mirror
// is returned with errFederationMirror.
//
// A new KV_fed-config gets the epoch 1 in its metadata, the mark that its
// promotion needs no notice (the epoch of a publish always comes from the
// metadata), and a new lineage: the key lineage of fed-config
// (structs.FederationLineageKey), which the mirrors carry and a promotion
// keeps, so a region tells the copies of this config from those of another
// (raiseFederationEpochIfBack, oldOriginMayDiscard). An existing
// KV_fed-config without one gets one too, and a key that holds another value
// than the lineage recorded gets that lineage back (keepFederationLineage).
// The repair, and a lineage made for a config that holds messages, are logged
// to logger.
//
// A capacity or registry source carries a generation in its metadata
// (MetaFederationGeneration): a new UUID when it is made, so a
// source made again, whose sequences start at 1, has another one than the
// source its mirrors follow. An existing source without one (made before
// generations, or carried over from such a store) gets one; one that has it
// keeps it.
func ensureFederationSource(ctx context.Context, js jetstream.JetStream, spec bus.FederationStreamSpec, replicas int, logger log.Logger) (jetstream.Stream, error) {
	generated := !isFederationOriginStream(spec.Name)
	stream, err := js.Stream(ctx, spec.Name)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		cfg := spec.SourceConfig(replicas)
		var lineage string
		switch {
		case spec.Name == bus.FederationConfigStream:
			lineage = uuid.Generate()
			cfg.Metadata = map[string]string{
				bus.MetaFederationEpoch:             "1",
				bus.MetaFederationPromotionNotified: "1",
				bus.MetaFederationLineage:           lineage,
			}
		case generated:
			cfg.Metadata = map[string]string{bus.MetaFederationGeneration: uuid.Generate()}
		}
		stream, err = js.CreateStream(ctx, cfg)
		if err != nil {
			return nil, fmt.Errorf("creating the federation stream %s: %w", spec.Name, err)
		}
		if lineage != "" {
			if err := writeFederationLineage(ctx, js, lineage, logger); err != nil {
				return nil, err
			}
		}
		return stream, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the federation stream %s: %w", spec.Name, err)
	}

	cfg := stream.CachedInfo().Config
	if cfg.Mirror != nil {
		return stream, fmt.Errorf("federation stream %s: %w", spec.Name, errFederationMirror)
	}
	if spec.Name == bus.FederationConfigStream {
		if err := keepFederationLineage(ctx, js, stream, logger); err != nil {
			return nil, err
		}
	}
	needGeneration := generated && cfg.Metadata[bus.MetaFederationGeneration] == ""
	if cfg.Replicas != replicas || needGeneration {
		err = updateFederationStream(ctx, js, spec.Name, func(c *jetstream.StreamConfig) {
			c.Replicas = replicas
			// Checked again on the configuration just read: a generation
			// is never replaced.
			if generated && c.Metadata[bus.MetaFederationGeneration] == "" {
				if c.Metadata == nil {
					c.Metadata = map[string]string{}
				}
				c.Metadata[bus.MetaFederationGeneration] = uuid.Generate()
			}
		})
		if err != nil {
			return nil, err
		}
	}
	return stream, nil
}

// ensureFederationMirror makes the stream of spec a mirror of the stream of
// that name in the domain of spec.SourceRegion, with the given replicas. A
// mirror that follows that source is kept by keepFederationMirror: its
// replicas, and the generation of a capacity or registry source.
//
// A missing mirror is made only once pass.sourceReady reports that the sources of
// the source's region are reachable over the links (federationProbeRegion).
// Made before that, it would sit in NATS's wait for its consumer (30 s) or in
// its back-off after a failed setup (up to 2 minutes); made after, NATS keeps
// it following, also across a link that drops and comes back. NATS can't
// point a mirror at another source, so a mirror that follows another domain
// or stream is deleted and made again, under the same gate, and only once the
// durable of the new pair can be reset (pass.resetDurable). Until then the
// stale mirror stays as the region's copy: after an origin moves, the new
// origin has the durable only once it has promoted its own copy.
//
// A mirror of the packages or the config that follows another domain is the
// copy a spoke has of the old origin. It may be the only copy of the
// versions it holds, so it is replaced under the gate of the sources of an
// old origin (oldOriginMayDiscard), not as soon as the durable can be reset:
// the new origin must report the lineage of the copy, an epoch above its
// pair and a version at least its version. A new origin that made a config
// of its own, or promoted a copy that was behind this one, leaves the mirror
// in place, with the reason logged once.
//
// A source of the packages or the config found here is that of an old origin,
// which discards its sources and mirrors the new one once the new origin has
// promoted its own copy, and not before (oldOriginMayDiscard): its sources may
// be the only authoritative copy, while the block may name a region by
// mistake, or one with a mirror behind its source, or with no mirror. Before
// it deletes a source it stops reporting its version
// (retractFederationVersion). A capacity or registry stream that is a source
// where a mirror belongs is left alone and logged: only its region writes it.
//
// A capacity or registry mirror records the generation of its source
// (keepFederationMirror); a mirror made here records it from the start when
// the source answers with one. A mirror made here also records the time of
// a rebuild for a lost message inside federationHealInterval
// (federationHealth.healedWithin): a rebuild that deleted the mirror but
// could not make it again leaves the making to this pass.
func (s *Server) ensureFederationMirror(ctx context.Context, js jetstream.JetStream, spec bus.FederationStreamSpec, replicas int, pass *federationPass) error {
	stream, err := js.Stream(ctx, spec.Name)
	if err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
		return fmt.Errorf("reading the federation stream %s: %w", spec.Name, err)
	}
	var stale *jetstream.StreamSource
	var oldSource bool
	if err == nil {
		info := stream.CachedInfo()
		switch {
		case federationMirrorOK(info, spec, s.config.Region):
			return s.keepFederationMirror(ctx, js, spec, info, replicas, pass)
		case info.Config.Mirror == nil && !isFederationOriginStream(spec.Name):
			s.logger.Warn("federation: the stream is a source where a mirror belongs, leaving it",
				"stream", spec.Name, "source_region", spec.SourceRegion)
			return nil
		}
		stale = info.Config.Mirror
		oldSource = stale == nil
	}

	// The copy of the packages or the config that another origin left here,
	// its source or a mirror of it, goes only for a new origin that holds
	// what the copy holds.
	otherOrigin := oldSource ||
		stale != nil && isFederationOriginStream(spec.Name) && !federationMirrorFollows(stale, spec.SourceRegion)
	if otherOrigin {
		discard, err := s.oldOriginMayDiscard(ctx, js, spec.SourceRegion, pass)
		if err != nil || !discard {
			return err
		}
	} else if !pass.sourceReady(ctx, spec.SourceRegion) {
		return nil
	}
	switch {
	case oldSource:
		// The version the region reports is what another region discards
		// its own copy for: it goes before the sources it vouches for.
		if err := retractFederationVersion(ctx, js, s.config.Region); err != nil {
			return err
		}
		s.logger.Info("federation: discarding the source of the old origin",
			"stream", spec.Name, "origin", spec.SourceRegion)
		if err := js.DeleteStream(ctx, spec.Name); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
			return fmt.Errorf("deleting the federation source %s: %w", spec.Name, err)
		}
	case stale != nil:
		var prefix string
		if stale.External != nil {
			prefix = stale.External.APIPrefix
		}
		var durable string
		if stale.Consumer != nil {
			durable = stale.Consumer.Name
		}
		// The stale mirror is the region's only copy until the new one is
		// made, so it stays until the durable of the new pair can be reset:
		// a new origin has it only once it has promoted its own copy.
		if err := pass.resetDurable(ctx, js, spec, s.config.Region, 1); err != nil {
			if federationDurableNotReady(err) {
				s.logger.Debug("federation: the durable of the new source can't be reset yet, the mirror that follows another source stays",
					"stream", spec.Name, "mirrors", stale.Name, "api_prefix", prefix, "durable", durable,
					"source_region", spec.SourceRegion, "error", err)
				return nil
			}
			return err
		}
		s.logger.Info("federation: replacing a mirror that follows another source or durable",
			"stream", spec.Name, "mirrors", stale.Name, "api_prefix", prefix, "durable", durable,
			"source_region", spec.SourceRegion)
		if err := js.DeleteStream(ctx, spec.Name); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
			return fmt.Errorf("deleting the federation mirror %s: %w", spec.Name, err)
		}
	}
	var generation string
	if !isFederationOriginStream(spec.Name) {
		generation = pass.sourceGeneration(ctx, spec)
	}
	healed := s.federation.health.healedWithin(spec.Name, time.Now())
	return s.createFederationMirror(ctx, js, spec, replicas, generation, healed, pass)
}

// keepFederationMirror keeps a mirror that follows the source of spec: it
// sets its replicas (a change is logged at Info), and a capacity or registry
// mirror follows the generation
// of its source, read over the links (pass.sourceGeneration):
//
//   - the mirror records no generation (made before generations, or while its
//     source had none): it records the source's, in one update with the
//     replicas (updateFederationStream, which sends the Mirror back as it is);
//   - the mirror records another generation: the source was made again, and
//     the mirror would drop its messages as not above the sequences it has.
//     NATS can't reset a mirror, so it is deleted and made again with the new
//     generation;
//   - the source is not reachable, not found, or has no generation: the
//     generation is left as it is. A mirror is deleted only for a generation
//     its source answered with, never for a lost link.
//
// A mirror without a record records whatever generation its source answers
// with now, so a source made again between the mirror's creation and its
// first record binds the mirror to the new generation, past the sequences it
// already has; ensureFederationMirror records the generation when it makes a
// mirror, which narrows that window to a source that had none at the time.
//
// A mirror that reports an error, while its source's region is reachable, has
// its durable reset to the sequence after its own last one, once in the pass
// (resetFederationMirrorOnError). The mirror's own last sequence is the
// position, so a durable that went past it is brought back and the mirror
// skips nothing. NATS's own setup of the mirror, which it retries after an
// error, resets the durable to its ack floor instead, and it can run first.
// A lost durable is not such an error: the mirror only stops getting
// deliveries (resetFederationMirrorOnError says how it comes back).
//
// The health of the mirror is then taken from info (federationHealth.mirror):
// an error, or a lag that does not move, is logged once per change. Last, a
// mirror that lost a message its source still holds, which that race can
// cause, is rebuilt (checkFederationMirrorLoss), also in a pass whose update
// of the replicas or the generation failed; the errors of both are returned.
// A rebuild in a pass whose update failed makes the mirror with the replicas
// it has (info), not the target that could not be set.
func (s *Server) keepFederationMirror(ctx context.Context, js jetstream.JetStream, spec bus.FederationStreamSpec, info *jetstream.StreamInfo, replicas int, pass *federationPass) error {
	var generation string
	if !isFederationOriginStream(spec.Name) {
		generation = pass.sourceGeneration(ctx, spec)
	}
	recorded := info.Config.Metadata[bus.MetaFederationSourceGeneration]
	if generation != "" && recorded != "" && generation != recorded {
		s.logger.Info("federation: the source was made again, making its mirror again",
			"stream", spec.Name, "source_region", spec.SourceRegion,
			"generation", generation, "recorded_generation", recorded)
		if err := js.DeleteStream(ctx, spec.Name); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
			return fmt.Errorf("deleting the federation mirror %s: %w", spec.Name, err)
		}
		return s.createFederationMirror(ctx, js, spec, replicas, generation, time.Time{}, pass)
	}
	s.resetFederationMirrorOnError(ctx, js, spec, info, pass)
	s.federation.health.mirror(s.logger.With("source_region", spec.SourceRegion), info,
		pass.accountInfo(ctx), s.busMaxPayload())

	// A failed update does not skip the loss check: an update that fails on
	// every pass (three replicas with a peer missing) would never heal. The
	// rebuild then keeps the replicas the mirror has: the target failed to
	// place, and a mirror made again with it would fail the same way and leave
	// no mirror; a later pass raises the replicas once the update succeeds.
	var updateErr error
	record := generation != "" && recorded == ""
	if record || info.Config.Replicas != replicas {
		updateErr = updateFederationStream(ctx, js, spec.Name, func(c *jetstream.StreamConfig) {
			c.Replicas = replicas
			if record && c.Metadata[bus.MetaFederationSourceGeneration] == "" {
				if c.Metadata == nil {
					c.Metadata = map[string]string{}
				}
				c.Metadata[bus.MetaFederationSourceGeneration] = generation
			}
		})
		if updateErr == nil && info.Config.Replicas != replicas {
			s.logger.Info("federation: set the replicas of the mirror",
				"stream", spec.Name, "source_region", spec.SourceRegion, "replicas", replicas, "was", info.Config.Replicas)
		}
	}
	healReplicas := replicas
	if updateErr != nil {
		healReplicas = info.Config.Replicas
	}
	return errors.Join(updateErr, s.checkFederationMirrorLoss(ctx, js, spec, healReplicas, pass))
}

// busMaxPayload is the largest message of the bus: the margin within which
// an account counts as full.
func (s *Server) busMaxPayload() int64 {
	if s.config.Bus == nil {
		return 0
	}
	return int64(s.config.Bus.MaxPayload)
}

// resetFederationMirrorOnError resets the durable a mirror follows to the
// sequence after the mirror's own last one (pass.resetDurable) when the mirror
// reports an error (Mirror.Error of info) and the region of its source is
// reachable in this pass (pass.sourceReady). The reset is sent at most once
// per mirror and pass (pass.reset).
//
// The mirror's own last sequence is its position, not the durable's: NATS
// stores a mirror by source sequence, drops a delivery at or below the last
// one, and fills a jump past the next one with markers of a skip. Reset to the
// sequence after it, a durable that went past the mirror is brought back, so
// the mirror skips nothing.
//
// A durable that was lost (deleted, or made again by its source) sets no
// error on the mirror, so this reset does not cover it: the reset of NATS's
// own setup of the mirror times out, and the setup waits for a delivery and
// tries again. Once the source has made the durable again, that reset brings
// it to its ack floor; the mirror drops what it already holds, so it stores
// nothing twice.
//
// A reset that fails is logged at debug level, and the next pass tries again;
// the error of the mirror stays visible in its info.
//
// The reset does not win every race: NATS's own setup of the mirror, which it
// retries after an error, resets the durable to its ack floor, and it can run
// before this reset. A durable whose ack floor is past the mirror's last
// sequence then makes the mirror skip.
func (s *Server) resetFederationMirrorOnError(ctx context.Context, js jetstream.JetStream, spec bus.FederationStreamSpec, info *jetstream.StreamInfo, pass *federationPass) {
	if info.Mirror == nil || info.Mirror.Error == nil || !pass.sourceReady(ctx, spec.SourceRegion) ||
		!federationOnce(pass.reset, spec.Name) {
		return
	}
	seq := info.State.LastSeq + 1
	if err := pass.resetDurable(ctx, js, spec, s.config.Region, seq); err != nil {
		s.logger.Debug("federation: the durable of a mirror that reports an error can't be reset yet, the next pass tries again",
			"stream", spec.Name, "source_region", spec.SourceRegion, "seq", seq,
			"mirror_error", info.Mirror.Error, "error", err)
		return
	}
	s.logger.Debug("federation: reset the durable of a mirror that reports an error to the mirror's own position",
		"stream", spec.Name, "source_region", spec.SourceRegion, "seq", seq, "mirror_error", info.Mirror.Error)
}

// createFederationMirror makes the mirror of spec with the given replicas
// (FederationStreamSpec.MirrorConfig: no subjects, MirrorDirect off, the API
// prefix of the domain of the source's region, and the durable of this
// region on the source with its delivery subject). A generation that is not
// empty is recorded as the generation of the source, and a healed time that
// is not zero as the time of the rebuild for a lost message
// (MetaFederationHealed), which every later leader reads.
//
// The durable is reset to sequence 1 first (pass.resetDurable): it keeps
// its position across mirrors, and a new mirror starts empty, so it must be
// delivered every message again. Without the reset a mirror made again would
// get only what the source stores from now on. When the durable can't be
// reset yet (the source region has not made it, or the stream, or its
// JetStream is not up, or no answer comes over the links), no mirror is
// made: the error is logged at debug level and the next pass tries again.
// Any other error of the reset is returned.
func (s *Server) createFederationMirror(ctx context.Context, js jetstream.JetStream, spec bus.FederationStreamSpec, replicas int, generation string, healed time.Time, pass *federationPass) error {
	own := s.config.Region
	if err := pass.resetDurable(ctx, js, spec, own, 1); err != nil {
		if federationDurableNotReady(err) {
			s.logger.Debug("federation: the durable of the mirror can't be reset yet, the mirror waits",
				"stream", spec.Name, "source_region", spec.SourceRegion, "error", err)
			return nil
		}
		return err
	}
	cfg := spec.MirrorConfig(own, replicas)
	if generation != "" || !healed.IsZero() {
		cfg.Metadata = map[string]string{}
	}
	if generation != "" {
		cfg.Metadata[bus.MetaFederationSourceGeneration] = generation
	}
	if !healed.IsZero() {
		cfg.Metadata[bus.MetaFederationHealed] = healed.UTC().Format(time.RFC3339)
	}
	if _, err := js.CreateStream(ctx, cfg); err != nil {
		return fmt.Errorf("creating the federation mirror %s: %w", spec.Name, err)
	}
	s.logger.Info("federation: mirror created", "stream", spec.Name, "source_region", spec.SourceRegion)
	return nil
}

// resetFederationDurable resets the durable of the region own on the stream
// of spec, in the source's region, to the sequence seq, over the federation
// links: the request $JS.<FederationDomain(SourceRegion)>.API.CONSUMER.RESET.<stream>.<durable>,
// which the accounts of the links carry for the durable of the pair only. js
// must use a connection of ConnectFederation. The request goes through a
// service import, so its answer comes back on an _R_ subject the links carry,
// and the reply subject of the requester never leaves its server. No answer
// within federationProbeTimeout is nats.ErrNoResponders or the deadline of
// the context; an answer that is an error a *jetstream.APIError.
func resetFederationDurable(ctx context.Context, js jetstream.JetStream, spec bus.FederationStreamSpec, own string, seq uint64) error {
	durable := bus.FederationMirrorConsumer(spec.SourceRegion, own)
	remote, err := jetstream.NewWithDomain(js.Conn(), bus.FederationDomain(spec.SourceRegion))
	if err != nil {
		return fmt.Errorf("resetting the durable %s of the region %s: %w", durable, spec.SourceRegion, err)
	}
	ctx, cancel := context.WithTimeout(ctx, federationProbeTimeout)
	defer cancel()
	if _, err := remote.ResetConsumerToSequence(ctx, spec.Name, durable, seq); err != nil {
		return fmt.Errorf("resetting the durable %s of the region %s to %d: %w", durable, spec.SourceRegion, seq, err)
	}
	return nil
}

// federationDurableNotReady reports whether a reset of a durable failed
// because the source region is not ready for it yet: the durable or its
// stream is not made, the JetStream of the region's account is not up, or no
// answer came over the links. A mirror then waits for a later pass. Only
// those errors count: a deterministic failure (an empty reset response, an
// invalid name, an answer that can't be decoded, a closed connection) is not
// a wait, and is returned.
func federationDurableNotReady(err error) bool {
	return errors.Is(err, jetstream.ErrConsumerNotFound) || errors.Is(err, jetstream.ErrStreamNotFound) ||
		errors.Is(err, jetstream.ErrJetStreamNotEnabledForAccount) ||
		errors.Is(err, nats.ErrNoResponders) || errors.Is(err, nats.ErrTimeout) ||
		errors.Is(err, context.DeadlineExceeded)
}

// federationNoAnswer reports whether a read over the federation links got no
// answer from the region's JetStream: nobody answered (no responders, a
// timeout, any error that is not an answer of the JetStream API), or the
// answer is error 10039, JetStream not enabled. The links answer 10039 for a
// domain the region does not import (a pair whose source does not list the
// asker), so it says nothing of the region: it is no answer, never a
// reachable region, and nothing is deleted because of it. A missing stream and
// every other error of the API are answers.
func federationNoAnswer(err error) bool {
	if err == nil || errors.Is(err, jetstream.ErrStreamNotFound) {
		return false
	}
	var answer *jetstream.APIError
	if !errors.As(err, &answer) {
		return true
	}
	return errors.Is(err, jetstream.ErrJetStreamNotEnabledForAccount)
}

// federationProbeOutcome is the result of the probe for the error of the read
// of a region's capacity stream: nil, the gate opens, only for a read that
// worked or an answer of the API that is not "not found" and not "not
// enabled"; otherwise the error.
func federationProbeOutcome(err error) error {
	if err == nil {
		return nil
	}
	var answer *jetstream.APIError
	// federationNoAnswer takes "not found" as an answer; the gate does not.
	if errors.As(err, &answer) && !federationNoAnswer(err) && !errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil
	}
	return err
}

// federationSourceGeneration reads the generation of the source of spec, a
// capacity or registry stream of another region, from its metadata
// (MetaFederationGeneration) over the federation links
// (federationStreamInfo): "" when it has none. The links carry only reads of
// these streams; a generation is never written over them.
func federationSourceGeneration(ctx context.Context, js jetstream.JetStream, spec bus.FederationStreamSpec) (string, error) {
	info, err := federationStreamInfo(ctx, js, spec.SourceRegion, spec.Name)
	if err != nil {
		return "", err
	}
	return info.Config.Metadata[bus.MetaFederationGeneration], nil
}

// federationMirrorOK reports whether the stream follows the source of spec
// through the durable of the region own: it mirrors the stream of that name
// with the API prefix of the domain of the source's region,
// $JS.<FederationDomain(SourceRegion)>.API, which is what nats.go makes of
// StreamSource.Domain and what the server keeps, and names the durable of
// the pair and its delivery subject. A mirror without them, or with those of
// another pair, is made again: the links carry no other deliveries.
func federationMirrorOK(info *jetstream.StreamInfo, spec bus.FederationStreamSpec, own string) bool {
	m := info.Config.Mirror
	return m != nil && m.Name == spec.Name && m.External != nil &&
		m.External.APIPrefix == "$JS."+bus.FederationDomain(spec.SourceRegion)+".API" &&
		m.Consumer != nil &&
		m.Consumer.Name == bus.FederationMirrorConsumer(spec.SourceRegion, own) &&
		m.Consumer.DeliverSubject == bus.FederationDeliverSubject(spec.SourceRegion, own, spec.Name)
}

// federationProbeTimeout bounds one read of a stream of another region.
const federationProbeTimeout = 2 * time.Second

// federationStreamInfo reads the info of a stream of another region over the
// federation links: the request $JS.<FederationDomain(region)>.API.STREAM.INFO.<stream>,
// which the accounts of the links carry, exact and read-only, for the four
// streams of the federation of each region: KV_fed-config, OBJ_fed-packages,
// FED_CAPACITY_<r> and FED_REGISTRY_<r>. js must use a connection of
// ConnectFederation. The request goes through a service import, so its
// answer comes back on an _R_ subject the links carry, and the reply subject
// of the requester never leaves its server.
// The request reaches the region through whichever server of this region and
// of the hub holds a link. The errors keep their cause in the chain: a stream
// that is not made yet is jetstream.ErrStreamNotFound, any other answer of the
// region's JetStream API that is an error a *jetstream.APIError, and no answer
// within federationProbeTimeout nats.ErrNoResponders (nobody serves the
// domain) or the deadline of the context.
//
// It is the probe of the mirrors (federationProbeRegion) and the read of a
// source's metadata (federationSourceGeneration); the loss check reads a
// source's subjects through federationRemoteStream. With opts, e.g.
// jetstream.WithSubjectFilter, the info is read again with them, in the same
// federationProbeTimeout; nats.go asks for every page of the subjects.
func federationStreamInfo(ctx context.Context, js jetstream.JetStream, region, stream string, opts ...jetstream.StreamInfoOpt) (*jetstream.StreamInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, federationProbeTimeout)
	defer cancel()
	st, err := federationRemoteStream(ctx, js, region, stream)
	if err != nil {
		return nil, err
	}
	if len(opts) == 0 {
		return st.CachedInfo(), nil
	}
	info, err := st.Info(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("reading the stream %s of the region %s: %w", stream, region, err)
	}
	return info, nil
}

// federationRemoteStream reads a stream of another region over the
// federation links, in one request, as federationStreamInfo does, and returns
// its handle: CachedInfo is what was read, and Info reads again through the
// same domain. ctx bounds the request; the caller sets the timeout.
func federationRemoteStream(ctx context.Context, js jetstream.JetStream, region, stream string) (jetstream.Stream, error) {
	remote, err := jetstream.NewWithDomain(js.Conn(), bus.FederationDomain(region))
	if err != nil {
		return nil, fmt.Errorf("reading the stream %s of the region %s: %w", stream, region, err)
	}
	st, err := remote.Stream(ctx, stream)
	if err != nil {
		return nil, fmt.Errorf("reading the stream %s of the region %s: %w", stream, region, err)
	}
	return st, nil
}

// federationProbeRegion is the gate of a mirror of any stream of the region:
// it returns nil when the region's sources are reachable over the federation
// links, and otherwise why not. It reads the region's capacity stream
// (federationStreamInfo).
//
//   - The stream is found: the gate opens. The leader of a region makes the
//     capacity stream after the packages and the config in the same pass, so
//     in the origin it also stands for the two buckets.
//   - The stream is not found (jetstream.ErrStreamNotFound): the path is up,
//     but a mirror made now would fail its setup and wait in NATS's back-off,
//     up to 2 minutes, which only a new leaf connection resets. The gate stays
//     closed.
//   - Error 10039, JetStream not enabled: the gate stays closed. A link
//     answers 10039 for a domain the region does not import, e.g. a pair whose
//     source does not list the asker, so the answer comes from the link, not
//     from the region's JetStream.
//   - Any other answer of the JetStream API: the path is up, the gate opens.
//   - No answer (no responders, a timeout, any other error): the gate stays
//     closed.
//
// The local list of links can't tell: a server of the hub without the link of
// a region still reaches it through the server of the hub that has it.
func federationProbeRegion(ctx context.Context, js jetstream.JetStream, region string) error {
	_, err := federationStreamInfo(ctx, js, region, bus.FederationCapacityStream(region))
	return federationProbeOutcome(err)
}

// oldOriginMayDiscard is the gate of the copy of the packages and the config
// that another origin left in this region. First of all that is the sources
// of an old origin: a region whose KV_fed-config is a source while its
// block names another origin, newOrigin. It reports whether they may be
// discarded for mirrors of the new origin, which is so only when all hold:
//
//   - the capacity stream of the new origin answers over the links
//     (federationStreamInfo, a read the link grant allows);
//   - its metadata records the lineage of this region's KV_fed-config
//     (MetaFederationLineage, federationLineage): the new origin holds a
//     copy of this region's config, not a config of its own;
//   - its metadata records an epoch (MetaFederationEpoch, which
//     syncFederationCapacityMeta writes once the new origin's KV_fed-config
//     is a source) above the epoch this region stands at, which is the one
//     it reports itself (federationSourceEpoch): the higher of the epoch its
//     config records and the epoch of its own pair, that of its pointer, or
//     without a valid pointer the highest pair of its history entries
//     (federationOwnPair);
//   - its metadata records a version (MetaFederationVersion, the version of
//     the new origin's valid pointer, kept in step on every pass of the new
//     origin and reported only while the new origin holds the object of that
//     pointer in a source of its own, syncFederationCapacityMeta; no key is
//     version 0) at least the version of this region's own pair;
//   - when this region has a version, its metadata records the epoch that
//     version was published in (MetaFederationVersionEpoch), and it is not
//     below the epoch this region's own version was published in
//     (federationPublishedEpoch). The versions count on across the epochs
//     (federationNextPair), so the number alone decides wherever every
//     publish kept to that. The epoch holds the gate where one did not: a
//     history that started again at 1 in a later epoch stands, by its
//     number, below the versions of the epoch before, which a region may
//     hold without holding any of the later ones.
//
// A new origin with no mirror at all makes fresh sources at epoch 1 with a
// lineage of its own (ensureFederationSource): the old origin never discards
// its sources for it, whatever the epochs, and no lineage on either side
// counts as another lineage. The epoch is above only once the new origin has
// promoted a copy of this region's config (federationPromotionEpoch raises
// the epoch it finds), or has raised its epoch above the one this region
// reports, at or above its own (raiseFederationEpochIfBack): an old origin
// taking the role back, or two sources at one epoch. So the sources, which
// may be the only authoritative copy, are kept while the block names a region
// by mistake, or one with a mirror behind its source, or with no mirror.
// Checking a region before it becomes the origin is a procedure of a later
// phase (origin check). The version keeps the sources while the new origin promoted a copy
// that lagged behind this region's: they hold versions the new origin lacks,
// until it publishes up to this region's version. That covers a copy whose
// pointer arrived before its object, the two being separate streams: the new
// origin then reports no version until it publishes one whose object it
// holds, so the object only this region holds is not discarded for a pointer
// that names it.
//
// Otherwise the sources are kept, and why is logged once per change of what
// the new origin answers (noteOldOriginState): at error level when it answers
// with another lineage (naming both), without an epoch or with one that is
// not above, with a version that does not parse, with one below this
// region's (naming the version to publish up to on the new origin), or with
// one published in an earlier epoch than this region's, at debug
// level when it is not reachable. An error or no answer never discards.
//
// A spoke whose block names a new origin asks the same gate for the mirrors
// it has of the old origin (ensureFederationMirror): its KV_fed-config is a
// mirror that follows another domain than the new origin's, and its own pair
// and lineage are those of that copy. The messages then name the mirrors of
// the old origin. A copy without a pair, no pointer and no history entry,
// holds no version the new origin could lack, and a config that is missing
// or follows the new origin already is no copy of another origin: for those
// the gate of the mirrors decides (federationPass.sourceReady). The answer
// holds for the rest of the pass, so the packages and the config go
// together.
func (s *Server) oldOriginMayDiscard(ctx context.Context, js jetstream.JetStream, newOrigin string, pass *federationPass) (bool, error) {
	if pass.discardOld != nil {
		return *pass.discardOld, nil
	}
	discard, err := s.decideOldOrigin(ctx, js, newOrigin, pass)
	if err != nil {
		return false, err
	}
	pass.discardOld = &discard
	return discard, nil
}

// federationOwnPair returns the pair the gate of an old origin compares with
// what the new origin reports (federationCopyPair), with the epoch the
// version of that pair was published in (federationPublishedEpoch), and logs
// a value on current that is no pointer: as that of the config of an old
// origin, or of the copy of a spoke when configStream is a mirror.
func (s *Server) federationOwnPair(ctx context.Context, configStream jetstream.Stream) (pair structs.FederationPair, published uint64, err error) {
	pointer, pair, invalid, err := federationCopyPair(ctx, configStream)
	switch {
	case invalid == nil:
	case configStream.CachedInfo().Config.Mirror != nil:
		s.logInvalidFederationPointer("federation: this region's copy of the config holds no valid pointer, taking the highest pair of its history", invalid)
	default:
		s.logInvalidFederationPointer("federation: the config of the old origin holds no valid pointer, taking the highest pair of its history", invalid)
	}
	return pair, federationPublishedEpoch(pointer, pair), err
}

// federationPublishedEpoch returns the epoch the version of a copy of
// fed-config was published in, pair being the pair the copy stands at and
// pointer its valid pointer, nil for none (federationCopyPair). For a pointer
// it is the epoch in the name of its object: a promotion and a raise write
// their epoch on the pointer of a version published before, and leave the
// object. Without a pointer the pair is that of a history key, which is the
// pair the version was published as.
func federationPublishedEpoch(pointer *structs.FederationPointer, pair structs.FederationPair) uint64 {
	if pointer == nil {
		return pair.Epoch
	}
	epoch, _, _, err := structs.ParseFederationObjectName(pointer.Object)
	if err != nil {
		// No valid pointer has such a name (FederationPointer.Validate).
		return pointer.Epoch
	}
	return epoch
}

// federationCopyPair returns the pair a copy of fed-config, configStream,
// stands at: the epoch and the version of its pointer, which is returned
// too. Without a valid pointer (a value that is no pointer, returned as
// invalid, or a deleted or purged key) it is the highest pair of the history
// entries, which the next publish (federationNextPair) and a promotion
// (federationPromotionEpoch) go on above: the versions were published all
// the same, and
// the pair 0.0 would open the gate of an old origin for any promoted copy.
// It is 0.0 only for a copy with neither.
func federationCopyPair(ctx context.Context, configStream jetstream.Stream) (pointer *structs.FederationPointer, pair structs.FederationPair, invalid, err error) {
	pointer, _, err = federationCurrent(ctx, configStream)
	switch {
	case errors.Is(err, errFederationPointerInvalid):
		pointer, invalid = nil, err
	case err != nil:
		return nil, structs.FederationPair{}, nil, err
	case pointer != nil:
		return pointer, structs.FederationPair{Epoch: pointer.Epoch, Version: pointer.Version}, nil, nil
	}
	keys, _, err := federationHistory(ctx, configStream)
	if err != nil {
		return nil, structs.FederationPair{}, nil, err
	}
	if highest := federationHighestPair(keys); highest != nil {
		pair = *highest
	}
	return nil, pair, invalid, nil
}

// federationSourceEpoch returns the epoch a source of fed-config stands at:
// the higher of the epoch its metadata records (MetaFederationEpoch) and the
// epoch of its pair (federationCopyPair). The two differ while a promotion
// or a raise has recorded its epoch and not yet rewritten the pointer, and
// for a pointer written by hand above the recorded epoch. A region reports
// this epoch, compares it at the gate of its sources and raises from it, so
// that what the other regions read of it is what it acts on. ok is false
// for a config with neither; err is that of a recorded epoch that does not
// parse.
func federationSourceEpoch(meta map[string]string, pair structs.FederationPair) (epoch uint64, ok bool, err error) {
	recorded, ok, err := federationMetaEpoch(bus.FederationConfigStream, meta, bus.MetaFederationEpoch)
	if err != nil {
		return 0, false, err
	}
	return max(recorded, pair.Epoch), ok || pair.Epoch > 0, nil
}

// decideOldOrigin is the decision of oldOriginMayDiscard, made once per pass.
func (s *Server) decideOldOrigin(ctx context.Context, js jetstream.JetStream, newOrigin string, pass *federationPass) (bool, error) {
	configStream, err := js.Stream(ctx, bus.FederationConfigStream)
	switch {
	case errors.Is(err, jetstream.ErrStreamNotFound):
		return pass.sourceReady(ctx, newOrigin), nil
	case err != nil:
		return false, fmt.Errorf("reading the federation stream %s: %w", bus.FederationConfigStream, err)
	}
	// A config that is a mirror is the copy of a spoke.
	mirror := configStream.CachedInfo().Config.Mirror
	if federationMirrorFollows(mirror, newOrigin) {
		s.noteOldOriginState("")
		return pass.sourceReady(ctx, newOrigin), nil
	}
	lineage, err := federationLineage(ctx, configStream)
	if err != nil {
		return false, err
	}
	ownPair, published, err := s.federationOwnPair(ctx, configStream)
	if err != nil {
		return false, err
	}
	if mirror != nil && ownPair == (structs.FederationPair{}) {
		// The copy of a spoke without a version: nothing the new origin
		// could lack.
		s.noteOldOriginState("")
		return pass.sourceReady(ctx, newOrigin), nil
	}
	own, ownVersion := ownPair.Epoch, ownPair.Version
	if mirror == nil {
		// A source stands at the epoch it reports.
		own, _, err = federationSourceEpoch(configStream.CachedInfo().Config.Metadata, ownPair)
		if err != nil {
			return false, err
		}
	}
	gate := federationCopyGate{logger: s.logger, spoke: mirror != nil, origin: newOrigin}

	name := bus.FederationCapacityStream(newOrigin)
	info, err := federationStreamInfo(ctx, js, newOrigin, name)
	if err != nil {
		// As the gate of the mirrors: no answer, or no capacity stream yet,
		// is a region not reachable for the rest of the pass.
		if federationNoAnswer(err) || errors.Is(err, jetstream.ErrStreamNotFound) {
			pass.ready[newOrigin] = false
		}
		if s.noteOldOriginState(gate.state("unreachable")) {
			gate.unreachable(err)
		}
		return false, nil
	}
	pass.ready[newOrigin] = true
	meta := info.Config.Metadata
	if theirs := meta[bus.MetaFederationLineage]; lineage == "" || theirs != lineage {
		if s.noteOldOriginState(gate.state(fmt.Sprintf("lineage/%q/%q", theirs, lineage))) {
			gate.otherLineage(theirs, lineage)
		}
		return false, nil
	}
	recorded := meta[bus.MetaFederationEpoch]
	epoch, ok, err := federationMetaEpoch(name, meta, bus.MetaFederationEpoch)
	if err != nil || !ok || epoch <= own {
		if s.noteOldOriginState(gate.state(fmt.Sprintf("epoch/%q/%d", recorded, own))) {
			gate.epochNotAbove(recorded, own, err)
		}
		return false, nil
	}

	// No version is a new origin without a valid pointer, or without the
	// object of its pointer: version 0.
	recordedVersion := meta[bus.MetaFederationVersion]
	version, _, err := federationMetaEpoch(name, meta, bus.MetaFederationVersion)
	if err != nil {
		if s.noteOldOriginState(gate.state(fmt.Sprintf("version/%q", recordedVersion))) {
			gate.versionInvalid(recordedVersion, ownVersion, err)
		}
		return false, nil
	}
	if version < ownVersion {
		if s.noteOldOriginState(gate.state(fmt.Sprintf("behind/%d/%d", version, ownVersion))) {
			gate.behind(structs.FederationPair{Epoch: epoch, Version: version}, structs.FederationPair{Epoch: own, Version: ownVersion})
		}
		return false, nil
	}
	// The number is at least this region's. It counts only for a version
	// published in the epoch of this region's version or a later one: the
	// versions of an earlier epoch are not those this region holds,
	// whatever their numbers. A region without a version holds none the
	// new origin could lack.
	recordedVersionEpoch := meta[bus.MetaFederationVersionEpoch]
	versionEpoch, ok, err := federationMetaEpoch(name, meta, bus.MetaFederationVersionEpoch)
	if ownVersion > 0 && (err != nil || !ok || versionEpoch < published) {
		if s.noteOldOriginState(gate.state(fmt.Sprintf("published/%q/%d/%d", recordedVersionEpoch, version, published))) {
			gate.earlierEpoch(recordedVersionEpoch, version, structs.FederationPair{Epoch: published, Version: ownVersion}, err)
		}
		return false, nil
	}
	s.noteOldOriginState("")
	return true, nil
}

// federationMirrorFollows reports whether mirror, the mirror of a stream of
// this region, follows a stream in the domain of region. A nil mirror, that
// of a source, follows none.
func federationMirrorFollows(mirror *jetstream.StreamSource, region string) bool {
	return mirror != nil && mirror.External != nil &&
		mirror.External.APIPrefix == "$JS."+bus.FederationDomain(region)+".API"
}

// federationMirrorDomain returns the JetStream domain mirror reads from, as
// the server keeps it in the API prefix of the mirror ("$JS.<domain>.API"),
// and "" for a mirror of a local stream, a nil mirror, or another prefix.
func federationMirrorDomain(mirror *jetstream.StreamSource) string {
	if mirror == nil || mirror.External == nil {
		return ""
	}
	domain, ok := strings.CutPrefix(mirror.External.APIPrefix, "$JS.")
	if !ok {
		return ""
	}
	domain, ok = strings.CutSuffix(domain, ".API")
	if !ok {
		return ""
	}
	return domain
}

// federationCopyGate logs why a region keeps its copy of the packages and
// the config when its block names the new origin (oldOriginMayDiscard): the
// sources of an old origin, or the mirrors a spoke has of the old origin
// (spoke). Each message is a constant, one per reason and kind of copy.
type federationCopyGate struct {
	logger log.Logger
	spoke  bool
	origin string
}

// state is the key of a reason for noteOldOriginState: it names the kind of
// the copy and the new origin beside what the new origin answered.
func (g federationCopyGate) state(reason string) string {
	kind := "sources"
	if g.spoke {
		kind = "mirrors"
	}
	return kind + "/" + g.origin + "/" + reason
}

// unreachable logs, at debug level, that the new origin did not answer.
func (g federationCopyGate) unreachable(err error) {
	if g.spoke {
		g.logger.Debug("federation: the new origin is not reachable, keeping the mirrors of the old origin",
			"origin", g.origin, "error", err)
		return
	}
	g.logger.Debug("federation: the new origin is not reachable, keeping the sources of the old origin",
		"origin", g.origin, "error", err)
}

// otherLineage logs that the new origin reports the lineage theirs, not the
// lineage of this region's copy.
func (g federationCopyGate) otherLineage(theirs, lineage string) {
	if g.spoke {
		g.logger.Error("federation: the new origin holds another federation lineage, keeping the mirrors of the old origin",
			"origin", g.origin, "origin_lineage", theirs, "lineage", lineage,
			"remedy", "name the origin whose config this region mirrors; to take the config of the new origin instead, "+
				"delete the streams "+bus.FederationConfigStream+" and "+bus.FederationPackagesStream+" of this region")
		return
	}
	g.logger.Error("federation: the new origin holds another federation lineage, keeping the sources of the old origin",
		"origin", g.origin, "origin_lineage", theirs, "lineage", lineage)
}

// epochNotAbove logs that the new origin records no epoch, one that does not
// parse (err) or one not above own, the epoch of this region's copy.
func (g federationCopyGate) epochNotAbove(recorded string, own uint64, err error) {
	args := []any{"origin", g.origin, "origin_epoch", recorded, "epoch", own}
	if err != nil {
		args = append(args, "error", err)
	}
	if g.spoke {
		args = append(args, "remedy", "the origin raises its epoch once it reads the epoch this region reports of its copy: "+
			"check that the origin lists this region and that the link to it is up, "+
			"or name the origin this region's copy came from")
		g.logger.Error("federation: the new origin has not promoted the config above the epoch of this region's copy, "+
			"keeping the mirrors of the old origin", args...)
		return
	}
	g.logger.Error("federation: the new origin has not promoted the config above the epoch of this region, "+
		"keeping the sources of the old origin", args...)
}

// versionInvalid logs that the version the new origin reports does not
// parse.
func (g federationCopyGate) versionInvalid(recorded string, own uint64, err error) {
	if g.spoke {
		g.logger.Error("federation: the version the new origin reports does not parse, keeping the mirrors of the old origin",
			"origin", g.origin, "origin_version", recorded, "version", own, "error", err)
		return
	}
	g.logger.Error("federation: the version the new origin reports does not parse, keeping the sources of the old origin",
		"origin", g.origin, "origin_version", recorded, "version", own, "error", err)
}

// behind logs that the new origin, at theirs, is at a version below that of
// own, the pair of this region's copy, with what to do about it.
func (g federationCopyGate) behind(theirs, own structs.FederationPair) {
	if g.spoke {
		g.logger.Error("federation: the new origin is at a version below this region's copy: "+
			"publish on the new origin until it reaches this region's version, or move the origin to the region whose copy is the newest",
			"origin", g.origin, "origin_epoch", theirs.Epoch, "origin_version", theirs.Version,
			"epoch", own.Epoch, "version", own.Version)
		return
	}
	g.logger.Error("federation: the new origin is at a version below this region's: "+
		"publish on the new origin until it reaches this region's version",
		"origin", g.origin, "origin_epoch", theirs.Epoch, "origin_version", theirs.Version,
		"epoch", own.Epoch, "version", own.Version)
}

// earlierEpoch logs that the version the new origin reports was published
// in an epoch (recorded, "" for none reported, with err when it does not
// parse) below the one the version of this region's copy was published in
// (own), so that its number does not say that the new origin holds what
// this region holds.
func (g federationCopyGate) earlierEpoch(recorded string, version uint64, own structs.FederationPair, err error) {
	args := []any{
		"origin", g.origin, "origin_version", version, "origin_version_epoch", recorded,
		"version", own.Version, "version_epoch", own.Epoch,
	}
	if err != nil {
		args = append(args, "error", err)
	}
	if g.spoke {
		g.logger.Error("federation: the version the new origin reports was published in an epoch before that of this region's copy, "+
			"or in none it names, keeping the mirrors of the old origin: "+
			"publish on the new origin, or move the origin to the region whose copy is the newest", args...)
		return
	}
	g.logger.Error("federation: the version the new origin reports was published in an epoch before that of this region's version, "+
		"or in none it names, keeping the sources of the old origin: publish on the new origin", args...)
}

// noteOldOriginState records what the new origin answered a region that
// keeps the copy another origin left (the sources of an old origin, the
// mirrors of a spoke; federationCopyGate.state), "" once it discards them,
// and reports whether that changed: only a change is logged.
func (s *Server) noteOldOriginState(state string) bool {
	prev := s.federation.oldOriginState.Swap(&state)
	if prev == nil {
		return state != ""
	}
	return *prev != state
}

// noteFederationObjectLacking records the object the pointer of the region's
// source of the config names and the region's source of the packages does
// not hold (lacking of syncFederationCapacityMeta), "" when it holds it or
// either is no source, and logs a change: at error level a new object the
// region lacks, at info level once it lacks none any more (it holds the
// object, its pointer names another, or its config or its packages are no
// source). While it lacks one the region reports no version,
// so an old origin, which may hold the only copy of that object, keeps its
// sources.
func (s *Server) noteFederationObjectLacking(lacking string) {
	prev := s.federation.lackingObject.Swap(&lacking)
	was := ""
	if prev != nil {
		was = *prev
	}
	switch {
	case lacking == was:
	case lacking != "":
		s.logger.Error("federation: the pointer of this region's config names a package object this region does not hold, "+
			"so it reports no version and an old origin keeps its sources: "+
			"publish the next version here, or move the origin back to a region that holds the object",
			"object_name", lacking)
	default:
		s.logger.Info("federation: the pointer of this region's config no longer names a package object this region lacks",
			"object_name", was)
	}
}

// federationCapacityMeta is what the capacity source of a region reports of
// its KV_fed-config: the epoch and the version of a source with the epoch
// that version was published in, the lineage, and
// the epoch and the version of the copy another origin left with the domain
// of the region that copy follows, each "" for no key.
type federationCapacityMeta struct {
	epoch, version, versionEpoch   string
	lineage                        string
	copyEpoch, copyVersion, copyOf string
}

// inStep reports whether the metadata of a capacity stream holds exactly
// the keys of m: a value for each non-empty one, no key for an empty one.
func (m federationCapacityMeta) inStep(meta map[string]string) bool {
	for _, kv := range m.keys() {
		v, ok := meta[kv[0]]
		if ok != (kv[1] != "") || v != kv[1] {
			return false
		}
	}
	return true
}

// apply writes the keys of m into meta, removing those m has none of.
func (m federationCapacityMeta) apply(meta map[string]string) {
	for _, kv := range m.keys() {
		if kv[1] == "" {
			delete(meta, kv[0])
		} else {
			meta[kv[0]] = kv[1]
		}
	}
}

// keys pairs each metadata key with its value in m.
func (m federationCapacityMeta) keys() [7][2]string {
	return [7][2]string{
		{bus.MetaFederationEpoch, m.epoch},
		{bus.MetaFederationVersion, m.version},
		{bus.MetaFederationVersionEpoch, m.versionEpoch},
		{bus.MetaFederationLineage, m.lineage},
		{bus.MetaFederationCopyEpoch, m.copyEpoch},
		{bus.MetaFederationCopyVersion, m.copyVersion},
		{bus.MetaFederationCopyOf, m.copyOf},
	}
}

// syncFederationCapacityMeta keeps the metadata of the region's capacity
// source in step with its KV_fed-config. While that stream is a source (the
// origin that promoted, or an old origin that still keeps its sources): the
// epoch the config stands at (MetaFederationEpoch), the higher of the epoch
// it records and the epoch of its pair (federationSourceEpoch), and the
// version of its valid pointer (MetaFederationVersion). A region whose
// KV_fed-config is a mirror, or missing, has both keys removed.
//
// The version is what another region discards its own copy for
// (oldOriginMayDiscard), so the region reports it only while it holds what
// the pointer names: OBJ_fed-packages is a source too, and the object of the
// pointer is whole in it (federationObjectComplete). The packages and the
// config are two streams, and a pointer may reach a mirror before its
// object: a region that was promoted in between holds a pointer whose object
// only the old origin has. It reports no version then, as without a valid
// pointer, and lacking names the object, "" otherwise; the caller logs it. A
// region whose OBJ_fed-packages is a mirror while its config is a source is
// discarding its sources: it reports no version either, and lacks nothing it
// should publish for. A source without a
// valid pointer reports the highest version of its history whose object it
// holds (federationHeldHistoryVersion).
//
// With the version goes the epoch it was published in
// (MetaFederationVersionEpoch): that of the object the pointer names
// (federationPublishedEpoch), or of the pair of that history entry. The
// region that reads the version compares the two epochs before the numbers
// count (decideOldOrigin).
//
// A region whose KV_fed-config is a mirror that does not follow origin, the
// origin its block names, holds the copy another origin left, which it keeps
// until the new origin holds it (oldOriginMayDiscard). It reports the pair of
// that copy (federationCopyPair) under keys of their own
// (MetaFederationCopyEpoch, MetaFederationCopyVersion), never under the keys
// of a source: no region discards its copy for them, and the origin raises
// its epoch above the copy's (raiseFederationEpochIfBack), which no source
// may be left to report. With them it reports the domain of the region the
// copy follows (MetaFederationCopyOf, federationMirrorDomain): the region
// that reads the pair must know whether the copy is of its own config, which
// it does not raise above. A mirror that follows the origin, a copy without a
// pair, and the origin itself before it promotes report none, so the keys go
// once the region follows the origin.
//
// The lineage of the config (MetaFederationLineage, federationLineage) is
// reported whether it is a source or a mirror, none when it holds none. It
// runs on every pass, so the version follows the publishes. The other
// metadata, the generation among them, is kept (updateFederationStream). A
// capacity stream that is a mirror or missing is left to the reconcile.
func syncFederationCapacityMeta(ctx context.Context, js jetstream.JetStream, region, origin string) (lacking string, err error) {
	var want federationCapacityMeta
	configStream, err := js.Stream(ctx, bus.FederationConfigStream)
	if err == nil {
		want.lineage, err = federationLineage(ctx, configStream)
		if err != nil {
			return "", err
		}
	}
	switch {
	case errors.Is(err, jetstream.ErrStreamNotFound):
	case err != nil:
		return "", fmt.Errorf("reading the federation stream %s: %w", bus.FederationConfigStream, err)
	case configStream.CachedInfo().Config.Mirror == nil:
		// An invalid value on current reports no version: the readers of
		// the pointer log the value.
		pointer, pair, _, err := federationCopyPair(ctx, configStream)
		if err != nil {
			return "", err
		}
		meta := configStream.CachedInfo().Config.Metadata
		switch epoch, ok, err := federationSourceEpoch(meta, pair); {
		case err != nil:
			// The readers refuse a recorded epoch that does not parse.
			want.epoch = meta[bus.MetaFederationEpoch]
		case ok:
			want.epoch = strconv.FormatUint(epoch, 10)
		}
		if pointer != nil {
			source, held, err := federationSourceHoldsObject(ctx, js, pointer.Object)
			if err != nil {
				return "", err
			}
			switch {
			case held:
				want.version = strconv.FormatUint(pointer.Version, 10)
				want.versionEpoch = strconv.FormatUint(federationPublishedEpoch(pointer, pair), 10)
			case source:
				lacking = pointer.Object
			}
		} else {
			held, err := federationHeldHistoryVersion(ctx, js, configStream)
			if err != nil {
				return "", err
			}
			if held != (structs.FederationPair{}) {
				want.version = strconv.FormatUint(held.Version, 10)
				want.versionEpoch = strconv.FormatUint(held.Epoch, 10)
			}
		}
	case region != origin && !federationMirrorFollows(configStream.CachedInfo().Config.Mirror, origin):
		// The copy another origin left: a spoke keeps it until the origin
		// it names holds it, and says where it stands.
		_, pair, _, err := federationCopyPair(ctx, configStream)
		if err != nil {
			return "", err
		}
		if pair != (structs.FederationPair{}) {
			want.copyEpoch = strconv.FormatUint(pair.Epoch, 10)
			want.copyVersion = strconv.FormatUint(pair.Version, 10)
			want.copyOf = federationMirrorDomain(configStream.CachedInfo().Config.Mirror)
		}
	}

	name := bus.FederationCapacityStream(region)
	capacity, err := js.Stream(ctx, name)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return lacking, nil
	}
	if err != nil {
		return "", fmt.Errorf("reading the federation stream %s: %w", name, err)
	}
	cfg := capacity.CachedInfo().Config
	if cfg.Mirror != nil || want.inStep(cfg.Metadata) {
		return lacking, nil
	}
	_, err = updateFederationStreamIf(ctx, js, name, func(c *jetstream.StreamConfig) bool {
		if c.Mirror != nil || want.inStep(c.Metadata) {
			return false
		}
		if c.Metadata == nil {
			c.Metadata = map[string]string{}
		}
		want.apply(c.Metadata)
		return true
	})
	return lacking, err
}

// retractFederationVersion removes the version, and the epoch it was
// published in, from the metadata of the
// region's capacity source (MetaFederationVersion,
// MetaFederationVersionEpoch), before the region
// discards the sources of an old origin: the version says that the region
// holds the object of its pointer, and a discard that stops halfway, or a
// leader that stops right after it, must not leave it standing until the next
// pass (syncFederationCapacityMeta, which also writes it again when the
// sources are still whole). The epoch stays, as long as the config is a
// source. A capacity stream that is missing or a mirror reports nothing.
func retractFederationVersion(ctx context.Context, js jetstream.JetStream, region string) error {
	name := bus.FederationCapacityStream(region)
	capacity, err := js.Stream(ctx, name)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading the federation stream %s: %w", name, err)
	}
	cfg := capacity.CachedInfo().Config
	if _, reported := cfg.Metadata[bus.MetaFederationVersion]; cfg.Mirror != nil || !reported {
		return nil
	}
	_, err = updateFederationStreamIf(ctx, js, name, func(c *jetstream.StreamConfig) bool {
		if _, reported := c.Metadata[bus.MetaFederationVersion]; c.Mirror != nil || !reported {
			return false
		}
		delete(c.Metadata, bus.MetaFederationVersion)
		delete(c.Metadata, bus.MetaFederationVersionEpoch)
		return true
	})
	return err
}

// federationHeldHistoryVersion returns what a source of fed-config without a
// valid pointer reports as its version: the highest pair that
// has a history entry in configStream and an object, whole, in the region's
// OBJ_fed-packages, which must be a source; the zero pair when there is none.
// The region reports its version, and its epoch as the epoch that version
// was published in. A region
// that promoted a copy whose pointer was lost holds those versions, and the
// other regions compare the version with the same history
// (federationCopyPair): without it they would wait until the new origin had
// published as many versions again, which adds nothing they lack. An object
// without a history entry was never published, and a history entry without
// its object is a version the region can't vouch for.
func federationHeldHistoryVersion(ctx context.Context, js jetstream.JetStream, configStream jetstream.Stream) (structs.FederationPair, error) {
	var none structs.FederationPair
	packages, err := js.Stream(ctx, bus.FederationPackagesStream)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return none, nil
	}
	if err != nil {
		return none, fmt.Errorf("reading the federation stream %s: %w", bus.FederationPackagesStream, err)
	}
	if packages.CachedInfo().Config.Mirror != nil {
		return none, nil
	}
	keys, _, err := federationHistory(ctx, configStream)
	if err != nil || len(keys) == 0 {
		return none, err
	}
	published := make(map[structs.FederationPair]bool, len(keys))
	for _, k := range keys {
		published[structs.FederationPair{Epoch: k.pointer.Epoch, Version: k.pointer.Version}] = true
	}
	info, err := packages.Info(ctx, jetstream.WithSubjectFilter(federationMetaPrefix+">"))
	if err != nil {
		return none, fmt.Errorf("listing the federation packages: %w", err)
	}
	objects := federationObjectVersions(info.State.Subjects)
	slices.SortFunc(objects, func(a, b federationVersion) int {
		return cmp.Or(b.pointer.Compare(a.pointer), strings.Compare(a.name, b.name))
	})
	for _, obj := range objects {
		if !published[structs.FederationPair{Epoch: obj.pointer.Epoch, Version: obj.pointer.Version}] {
			continue
		}
		whole, err := federationObjectComplete(ctx, packages, obj.name)
		if err != nil {
			return none, err
		}
		if whole {
			return structs.FederationPair{Epoch: obj.pointer.Epoch, Version: obj.pointer.Version}, nil
		}
	}
	return none, nil
}

// federationSourceHoldsObject reports whether the region's OBJ_fed-packages
// is a source, and whether it then holds the object name whole
// (federationObjectComplete). A stream that is missing or a mirror holds
// nothing the region can vouch for.
func federationSourceHoldsObject(ctx context.Context, js jetstream.JetStream, name string) (source, held bool, err error) {
	packages, err := js.Stream(ctx, bus.FederationPackagesStream)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("reading the federation stream %s: %w", bus.FederationPackagesStream, err)
	}
	if packages.CachedInfo().Config.Mirror != nil {
		return false, false, nil
	}
	held, err = federationObjectComplete(ctx, packages, name)
	return true, held, err
}

// federationObjectComplete reports whether the copy of fed-packages that
// packages is holds the object name whole: its meta, not marked deleted, and
// as many chunks under the NUID of the meta as the meta counts. A publish
// writes the chunks before the meta, and a mirror stores in the order of its
// source, so a copy can hold chunks without their meta; and a purge or a lost
// message can leave a meta without its chunks.
func federationObjectComplete(ctx context.Context, packages jetstream.Stream, name string) (bool, error) {
	msg, err := packages.GetLastMsgForSubject(ctx, federationMetaSubject(name))
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading the meta of the object %s: %w", name, err)
	}
	var meta jetstream.ObjectInfo
	if err := json.Unmarshal(msg.Data, &meta); err != nil || meta.NUID == "" || meta.Deleted {
		return false, nil
	}
	if meta.Chunks == 0 {
		return true, nil
	}
	subject := federationChunkSubject(meta.NUID)
	info, err := packages.Info(ctx, jetstream.WithSubjectFilter(subject))
	if err != nil {
		return false, fmt.Errorf("counting the chunks of the object %s: %w", name, err)
	}
	return info.State.Subjects[subject] >= uint64(meta.Chunks), nil
}

// deleteDroppedFederationMirrors deletes the capacity and registry mirrors
// that are none of specs: those of a region the list dropped. A source of
// such a name, and every other stream, is kept.
func (s *Server) deleteDroppedFederationMirrors(ctx context.Context, js jetstream.JetStream, specs []bus.FederationStreamSpec) error {
	listed := make(map[string]bool, len(specs))
	for _, spec := range specs {
		listed[spec.Name] = true
	}
	var dropped []string
	lister := js.ListStreams(ctx)
	for info := range lister.Info() {
		name := info.Config.Name
		report := strings.HasPrefix(name, bus.FederationCapacityStreamPrefix) ||
			strings.HasPrefix(name, bus.FederationRegistryStreamPrefix)
		if report && !listed[name] && info.Config.Mirror != nil {
			dropped = append(dropped, name)
		}
	}
	if err := lister.Err(); err != nil {
		return fmt.Errorf("listing the federation streams: %w", err)
	}

	var errs []error
	for _, name := range dropped {
		if err := js.DeleteStream(ctx, name); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
			errs = append(errs, fmt.Errorf("deleting the federation mirror %s: %w", name, err))
			continue
		}
		s.logger.Info("federation: deleted the mirror of a region no longer in the list", "stream", name)
	}
	return errors.Join(errs...)
}

// updateFederationStream reads the configuration of a stream, applies change
// to it and updates the stream. Every later update goes through it: the
// configuration comes from the server, so the existing metadata is kept and a
// mirror's Mirror is sent back as it is, which JetStream insists on.
func updateFederationStream(ctx context.Context, js jetstream.JetStream, name string, change func(*jetstream.StreamConfig)) error {
	_, err := updateFederationStreamIf(ctx, js, name, func(c *jetstream.StreamConfig) bool {
		change(c)
		return true
	})
	return err
}

// updateFederationStreamIf is updateFederationStream with a change that may
// decline: it returns false, after looking at the configuration just read, to
// leave the stream as it is. It reports whether the stream was updated.
func updateFederationStreamIf(ctx context.Context, js jetstream.JetStream, name string, change func(*jetstream.StreamConfig) bool) (bool, error) {
	stream, err := js.Stream(ctx, name)
	if err != nil {
		return false, fmt.Errorf("reading the federation stream %s: %w", name, err)
	}
	info, err := stream.Info(ctx)
	if err != nil {
		return false, fmt.Errorf("reading the federation stream %s: %w", name, err)
	}
	cfg := info.Config
	cfg.Metadata = maps.Clone(cfg.Metadata)
	if !change(&cfg) {
		return false, nil
	}
	if _, err := js.UpdateStream(ctx, cfg); err != nil {
		return false, fmt.Errorf("updating the federation stream %s: %w", name, err)
	}
	return true, nil
}

// FederationPromotionHook is told that the origin finished the promotion of
// its mirrors. The hook of the server publishes FederationOriginPromoted
// (federationEventHook); a test may replace it.
// The leader calls it from its reconcile loop, so it must not block for long.
//
// It is called at least once per promotion: the mark that it was called is
// written to the metadata of KV_fed-config after it returns, so after a crash
// or a failed write in between it is called again, by this leader or the
// next, with the same epoch. What it does must tolerate a duplicate.
type FederationPromotionHook interface {
	// FederationOriginPromoted reports that region, the origin, promoted
	// its mirrors and recorded epoch. pointer is the pointer the promotion
	// wrote, nil when the region had none (or the key current holds no
	// valid pointer).
	FederationOriginPromoted(ctx context.Context, region string, epoch uint64, pointer *structs.FederationPointer)
}

// errFederationPointerInvalid reports a value on the key current that is not
// a valid pointer, e.g. a JetStream API answer that reached the key (a known
// limit of the links). Every reader takes it as no pointer or refuses to act.
var errFederationPointerInvalid = errors.New("the federation pointer is not valid")

// federationPointerError is the error of a value on current that is no valid
// pointer: the revision of the key and why. It is errFederationPointerInvalid.
type federationPointerError struct {
	revision uint64
	err      error
}

func (e *federationPointerError) Error() string {
	return fmt.Sprintf("%v (revision %d): %v", errFederationPointerInvalid, e.revision, e.err)
}

func (e *federationPointerError) Unwrap() []error {
	return []error{errFederationPointerInvalid, e.err}
}

// logInvalidFederationPointer logs a value on current that is no valid
// pointer: as a warning once per revision of the key, at debug level on the
// later passes that find the same revision.
func (s *Server) logInvalidFederationPointer(msg string, err error) {
	var perr *federationPointerError
	if errors.As(err, &perr) && s.federation.warnedPointer.Swap(perr.revision) == perr.revision {
		s.logger.Debug(msg, "error", err)
		return
	}
	s.logger.Warn(msg, "error", err)
}

// federationCurrent reads the key current of the copy of fed-config that
// configStream is: the pointer and its revision, or nil and 0 when there is
// none (never written, deleted or purged). A value that does not decode or
// does not validate is returned with a *federationPointerError, which is
// errFederationPointerInvalid.
func federationCurrent(ctx context.Context, configStream jetstream.Stream) (*structs.FederationPointer, uint64, error) {
	msg, err := configStream.GetLastMsgForSubject(ctx, "$KV."+bus.FederationConfigBucket+"."+structs.FederationCurrentKey)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("reading the federation pointer: %w", err)
	}
	// A deleted or purged key leaves a marker without a value.
	if len(msg.Data) == 0 {
		return nil, 0, nil
	}
	pointer, err := parseFederationPointer(msg.Data, msg.Sequence)
	if err != nil {
		return nil, msg.Sequence, err
	}
	return pointer, msg.Sequence, nil
}

// federationLineage reads the key lineage of the copy of fed-config that
// configStream is (a source or a mirror): "" when there is none (never
// written, deleted or purged) or when its value is no lineage, an id as
// uuid.Generate makes, e.g. a JetStream API answer that reached the key. No
// lineage matches no other: the readers take it as another lineage.
func federationLineage(ctx context.Context, configStream jetstream.Stream) (string, error) {
	msg, err := configStream.GetLastMsgForSubject(ctx, "$KV."+bus.FederationConfigBucket+"."+structs.FederationLineageKey)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading the federation lineage: %w", err)
	}
	lineage := string(msg.Data)
	if !helper.IsUUID(lineage) {
		return "", nil
	}
	return lineage, nil
}

// keepFederationLineage gives the origin's KV_fed-config, configStream, a
// source, a lineage when it holds none. That is a config whose stream was
// made but whose key was not written (a failed write, done again here with
// the lineage the metadata recorded, MetaFederationLineage), or a mirror
// promoted before it received anything: the lineage is the first key a new
// config gets, so every copy that holds any key holds it. Such a config is
// fresh and gets a new lineage, recorded in the metadata first (the
// configuration is read again right before the update, and one that records
// a lineage by then keeps it), so every leader writes the same one. A config
// that holds messages should hold a lineage already: making one for it is
// logged.
//
// A key that holds another value than the lineage the metadata records, one
// that is no lineage (e.g. a JetStream API answer that reached the key) or
// another lineage, is written over with the recorded one
// (writeFederationLineage). A key that holds a lineage while the metadata
// records none is the lineage of a promoted mirror and is kept.
func keepFederationLineage(ctx context.Context, js jetstream.JetStream, configStream jetstream.Stream, logger log.Logger) error {
	lineage, err := federationLineage(ctx, configStream)
	if err != nil {
		return err
	}
	recorded := configStream.CachedInfo().Config.Metadata[bus.MetaFederationLineage]
	if lineage != "" && (lineage == recorded || !helper.IsUUID(recorded)) {
		return nil
	}
	if !helper.IsUUID(recorded) {
		fresh := uuid.Generate()
		stored, err := updateFederationStreamIf(ctx, js, bus.FederationConfigStream, func(c *jetstream.StreamConfig) bool {
			if c.Mirror != nil || helper.IsUUID(c.Metadata[bus.MetaFederationLineage]) {
				return false
			}
			if c.Metadata == nil {
				c.Metadata = map[string]string{}
			}
			c.Metadata[bus.MetaFederationLineage] = fresh
			return true
		})
		if err != nil {
			return fmt.Errorf("recording a federation lineage: %w", err)
		}
		if msgs := configStream.CachedInfo().State.Msgs; stored && msgs > 0 {
			logger.Warn("federation: making a new lineage for a config that holds messages",
				"stream", bus.FederationConfigStream, "messages", msgs, "lineage", fresh)
		}
		configStream, err = js.Stream(ctx, bus.FederationConfigStream)
		if err != nil {
			return fmt.Errorf("reading the federation stream %s: %w", bus.FederationConfigStream, err)
		}
	}
	made := configStream.CachedInfo().Config.Metadata[bus.MetaFederationLineage]
	if configStream.CachedInfo().Config.Mirror != nil || !helper.IsUUID(made) {
		return nil
	}
	return writeFederationLineage(ctx, js, made, logger)
}

// writeFederationLineage writes lineage, the lineage the origin's
// KV_fed-config records, on the key lineage of the source of fed-config: a
// key that holds it already is left as it is, and a key that holds another
// value is written over at its revision, which is logged.
func writeFederationLineage(ctx context.Context, js jetstream.JetStream, lineage string, logger log.Logger) error {
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	if err != nil {
		return fmt.Errorf("opening the bucket %s: %w", bus.FederationConfigBucket, err)
	}
	_, err = kv.Create(ctx, structs.FederationLineageKey, []byte(lineage))
	if err == nil {
		return nil
	}
	if !errors.Is(err, jetstream.ErrKeyExists) {
		return fmt.Errorf("writing the federation lineage: %w", err)
	}
	entry, err := kv.Get(ctx, structs.FederationLineageKey)
	if err != nil {
		return fmt.Errorf("reading the federation lineage: %w", err)
	}
	found := string(entry.Value())
	if found == lineage {
		return nil
	}
	if _, err := kv.Update(ctx, structs.FederationLineageKey, []byte(lineage), entry.Revision()); err != nil {
		return fmt.Errorf("writing the federation lineage over another value: %w", err)
	}
	args := []any{"lineage", lineage, "revision", entry.Revision()}
	// Another lineage is said; a value that is none may be long.
	if helper.IsUUID(found) {
		args = append(args, "found", found)
	} else {
		args = append(args, "found_bytes", len(found))
	}
	logger.Warn("federation: the lineage key of the config held another value, wrote the recorded lineage over it", args...)
	return nil
}

// parseFederationPointer decodes and validates the value of the key current
// at revision. A value that does not decode or does not validate is a
// *federationPointerError, which is errFederationPointerInvalid.
func parseFederationPointer(data []byte, revision uint64) (*structs.FederationPointer, error) {
	var pointer structs.FederationPointer
	if err := json.Unmarshal(data, &pointer); err != nil {
		return nil, &federationPointerError{revision: revision, err: err}
	}
	// JSON that is no pointer decodes into a zero value; Validate refuses it.
	if err := pointer.Validate(); err != nil {
		return nil, &federationPointerError{revision: revision, err: err}
	}
	return &pointer, nil
}

// federationHistoryEpoch returns the highest epoch of the history keys of the
// copy of fed-config that hold a history entry (federationHistory), 0 without
// one. A key whose name does not parse or whose value is no history entry,
// e.g. a JetStream API answer that reached history.18446744073709551615.1,
// does not count.
func federationHistoryEpoch(ctx context.Context, configStream jetstream.Stream) (uint64, error) {
	keys, _, err := federationHistory(ctx, configStream)
	if err != nil {
		return 0, err
	}
	var highest uint64
	for _, k := range keys {
		highest = max(highest, k.pointer.Epoch)
	}
	return highest, nil
}

// federationMetaEpoch parses an epoch, or a version, of the metadata of the
// stream name: ok is false when the key is absent.
func federationMetaEpoch(name string, meta map[string]string, key string) (epoch uint64, ok bool, err error) {
	v, ok := meta[key]
	if !ok {
		return 0, false, nil
	}
	epoch, err = strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("the metadata %s of %s: %w", key, name, err)
	}
	return epoch, true, nil
}

// promoteFederationStream turns the mirror of spec into a source: the stream's
// current configuration without its mirror, with the subjects of spec and the
// metadata merged in, in one update. JetStream allows removing a mirror; it
// stops the mirror and deletes its consumer at the source.
//
// The configuration is read again right before the update, and a stream that
// is no mirror any more is left as it is: another reconcile (a leader that
// has not noticed yet that it lost the leadership) promoted it meanwhile, and
// a second promotion would record a second epoch. It reports whether it
// promoted.
func promoteFederationStream(ctx context.Context, js jetstream.JetStream, spec bus.FederationStreamSpec, metadata map[string]string) (bool, error) {
	promoted, err := updateFederationStreamIf(ctx, js, spec.Name, func(c *jetstream.StreamConfig) bool {
		if c.Mirror == nil {
			return false
		}
		c.Mirror = nil
		c.Subjects = slices.Clone(spec.Subjects)
		if len(metadata) > 0 && c.Metadata == nil {
			c.Metadata = make(map[string]string, len(metadata))
		}
		maps.Copy(c.Metadata, metadata)
		return true
	})
	if err != nil {
		return false, fmt.Errorf("promoting the federation mirror %s: %w", spec.Name, err)
	}
	return promoted, nil
}

// ensureFederationOriginStream keeps a stream the origin is the source of (the
// packages or the config) with ensureFederationSource, and promotes it when it
// is a mirror. The promotion of the config records the epoch of the origin's
// first pointer, federationPromotionEpoch, or one above the epochs the listed
// regions report when one is at or above it (federationEpochAboveKnown), in
// its metadata in the same update, so it is recorded before anything else is
// written.
//
// A config that is a source already is checked in every pass
// (raiseFederationEpochIfBack): its epoch is raised only when a listed region
// of the same lineage reports one at or above it, which is a second source
// of the config, e.g. an old origin taking the role back from a region that
// promoted a copy of it.
//
// A new origin with no mirror at all makes fresh sources, the config at epoch
// 1 with a lineage of its own (ensureFederationSource): it never raises its
// epoch above a region of another lineage, and the old origin keeps its own
// sources then, whatever the epochs (oldOriginMayDiscard). Checking a region
// before it becomes the origin is a procedure of a later phase (origin
// check).
func (s *Server) ensureFederationOriginStream(ctx context.Context, js jetstream.JetStream, cfg *config.FederationConfig, spec bus.FederationStreamSpec, replicas int, pass *federationPass) error {
	stream, err := ensureFederationSource(ctx, js, spec, replicas, s.logger)
	if err == nil && spec.Name == bus.FederationConfigStream {
		_, err = s.raiseFederationEpochIfBack(ctx, js, cfg, stream, pass)
		return err
	}
	if !errors.Is(err, errFederationMirror) {
		return err
	}
	var metadata map[string]string
	logArgs := []any{"stream", spec.Name}
	if spec.Name == bus.FederationConfigStream {
		epoch, err := s.federationPromotionEpoch(ctx, stream)
		if err != nil {
			return err
		}
		epoch, err = federationEpochAboveKnown(ctx, js, cfg, stream, epoch, pass)
		if err != nil {
			return err
		}
		metadata = map[string]string{bus.MetaFederationEpoch: strconv.FormatUint(epoch, 10)}
		logArgs = append(logArgs, "epoch", epoch)
	}
	promoted, err := promoteFederationStream(ctx, js, spec, metadata)
	if err != nil {
		return err
	}
	if !promoted {
		s.logger.Info("federation: the mirror was promoted meanwhile, leaving it", "stream", spec.Name)
		return nil
	}
	s.logger.Info("federation: promoted the mirror to the source of the origin", logArgs...)
	return nil
}

// federationEpochAboveKnown returns the epoch a promotion of configStream,
// the mirror of the config, records: epoch, that of the copy
// (federationPromotionEpoch), or one above the highest epoch at or above it
// that a listed region of the copy's lineage reports (federationKnownEpoch).
// That is the epoch raiseFederationEpochIfBack would raise to on the next
// pass, with a second promotion event; taken here, one promotion does it. It
// happens when the copy holds no pointer, so that the promotion alone would
// record the epoch the old origin already stands at, and the old origin can
// be read while the region promotes. A region that can't be read then, or
// that names this region only later, is still raised above on a later pass.
// A copy without a lineage counts no region.
func federationEpochAboveKnown(ctx context.Context, js jetstream.JetStream, cfg *config.FederationConfig, configStream jetstream.Stream, epoch uint64, pass *federationPass) (uint64, error) {
	lineage, err := federationLineage(ctx, configStream)
	if err != nil || lineage == "" {
		return epoch, err
	}
	highest, _ := federationKnownEpoch(ctx, js, cfg, epoch, lineage, pass)
	switch {
	case highest == 0:
		return epoch, nil
	case highest == math.MaxUint64:
		return 0, fmt.Errorf("promoting %s: the epoch %d can't be raised", bus.FederationConfigStream, highest)
	}
	return highest + 1, nil
}

// federationPromotionEpoch returns the epoch the promotion of the mirror of the
// config records: one above the epoch of its pointer. Without a valid pointer
// (a mirror that never received one, or a value on current that is no
// pointer, which is logged), one above the highest epoch of its history
// entries (federationHistoryEpoch), 1 without any: a value on current can't
// lower the epoch.
func (s *Server) federationPromotionEpoch(ctx context.Context, configStream jetstream.Stream) (uint64, error) {
	pointer, _, err := federationCurrent(ctx, configStream)
	switch {
	case errors.Is(err, errFederationPointerInvalid):
		s.logInvalidFederationPointer("federation: the mirror of the config holds no valid pointer, promoting it without one", err)
	case err != nil:
		return 0, err
	}
	var epoch uint64
	if pointer != nil {
		epoch = pointer.Epoch
	} else {
		epoch, err = federationHistoryEpoch(ctx, configStream)
		if err != nil {
			return 0, err
		}
	}
	if epoch == math.MaxUint64 {
		return 0, fmt.Errorf("promoting %s: the epoch %d can't be raised", bus.FederationConfigStream, epoch)
	}
	return epoch + 1, nil
}

// raiseFederationEpochIfBack raises the epoch of the origin's config, which
// configStream is and which is a source already, when another listed region
// of the same lineage reports an epoch at or above the one it records
// (federationKnownEpoch). A region reports an epoch only while its own
// config is a source, so that region is a second source of this config:
//
//   - an old origin taking the role back: its config is still a source, with
//     the epoch it had, while the region that took the role over promoted a
//     copy of it above that epoch;
//   - the same at an equal epoch: the origin was at epoch 1 without a
//     pointer, and the region that took the role over promoted its copy from
//     no pointer, to 1 as well;
//   - two regions that each promoted a copy of the same base to the same
//     epoch, while the blocks of the regions disagreed on the origin.
//
// A spoke counts too, with the epoch of the copy another origin left with it
// (MetaFederationCopyEpoch): the copy of an interim origin that answers no
// more, while this region took the role back at a lower epoch. No source
// reports that epoch then, and the spoke replaces its copy only for an
// origin above it (oldOriginMayDiscard), so without the raise it would wait
// for good and take nothing this region publishes. A spoke reports a copy
// only while its config does not follow the origin it names: once it mirrors
// this region its copy is this region's own config, at this region's epoch,
// and counting that would raise the epoch on every pass.
//
// The spoke may name another origin than this region while its copy still
// follows this region: the origin is moving away from this region, which is
// alive and still names itself, and the spoke already has the new block. Its
// copy is this region's own config then too, and every raise would reach it
// through the mirror and come back as a higher copy epoch. So the spoke
// reports whose copy it holds (MetaFederationCopyOf), and a copy that
// follows this region, or that does not say which region it follows, counts
// for nothing (federationKnownEpoch).
//
// The other region, an old origin once its block names this one, keeps its
// sources until this region reports an epoch above its own
// (oldOriginMayDiscard), and never raises its own: at an equal epoch the two
// would wait for each other for good. The new epoch is one above the highest
// one reported. The version gate of the old origin is not touched by a raise:
// it still keeps its sources until this region's version reaches its own.
//
// Only a region of the same lineage counts (the key lineage of fed-config,
// federationLineage): a region that made a config of its own is no copy of
// this one, and a raise above it would open the gate of its sources. That
// keeps a new origin on fresh sources, at the epoch 1 with a lineage of its
// own, from raising above an old origin at the same epoch. A config without
// a lineage is never raised.
//
// Only the origin raises, and after a raise no region reports an epoch at or
// above its own, so a second pass raises nothing. Two regions raise in turn
// only while each names itself the origin and still reaches the other. The
// links follow the block (a region dials the origin it names, and one that
// names itself dials nobody), so that lasts only until the remote loop of
// the region that took the role, woken by the reload, removes its remote.
//
// The epoch is written as a promotion writes it: the configuration is read
// again right before the update, and one that is a mirror or records another
// epoch by then is left as it is (another reconcile changed it meanwhile).
// The same update removes the mark of the promotion's notice, which is below
// the new epoch, so finishFederationPromotion writes current with the new
// epoch and calls the promotion hook (FederationOriginPromoted), as for any
// promotion.
//
// A region that does not answer is left out: the epoch is raised above the
// epochs that answered, and a warning names the regions left out. A pass that
// raises nothing logs nothing. It reports whether it raised.
func (s *Server) raiseFederationEpochIfBack(ctx context.Context, js jetstream.JetStream, cfg *config.FederationConfig, configStream jetstream.Stream, pass *federationPass) (raised bool, err error) {
	meta := configStream.CachedInfo().Config.Metadata
	recorded, hasRecorded := meta[bus.MetaFederationEpoch]
	lineage, err := federationLineage(ctx, configStream)
	if err != nil || lineage == "" {
		return false, err
	}
	// The epoch this config stands at, which is what the region reports: a
	// pointer above the recorded epoch counts, so the raise goes above it.
	_, pair, _, err := federationCopyPair(ctx, configStream)
	if err != nil {
		return false, err
	}
	own, _, err := federationSourceEpoch(meta, pair)
	if err != nil {
		return false, err
	}
	highest, unknown := federationKnownEpoch(ctx, js, cfg, own, lineage, pass)
	if highest == 0 {
		return false, nil
	}
	if highest == math.MaxUint64 {
		return false, fmt.Errorf("raising the epoch of %s: the epoch %d can't be raised", bus.FederationConfigStream, highest)
	}
	epoch := highest + 1
	raised, err = updateFederationStreamIf(ctx, js, bus.FederationConfigStream, func(c *jetstream.StreamConfig) bool {
		if c.Mirror != nil {
			return false
		}
		if v, ok := c.Metadata[bus.MetaFederationEpoch]; ok != hasRecorded || v != recorded {
			return false
		}
		if c.Metadata == nil {
			c.Metadata = map[string]string{}
		}
		c.Metadata[bus.MetaFederationEpoch] = strconv.FormatUint(epoch, 10)
		delete(c.Metadata, bus.MetaFederationPromotionNotified)
		return true
	})
	if err != nil {
		return false, fmt.Errorf("raising the epoch of %s: %w", bus.FederationConfigStream, err)
	}
	if !raised {
		s.logger.Info("federation: the config changed meanwhile, leaving its epoch", "stream", bus.FederationConfigStream)
		return false, nil
	}
	if len(unknown) > 0 {
		s.logger.Warn("federation: the epoch of a listed region is unknown, raising above the epochs that answered",
			"regions", unknown, "epoch", epoch)
	}
	s.logger.Info("federation: raised the epoch of the origin above the epochs of the listed regions",
		"epoch", epoch, "previous_epoch", own, "highest_reported_epoch", highest)
	return true, nil
}

// federationKnownEpoch reads the epochs and the lineage that every listed
// region but the origin, the caller, reports on its own capacity source
// (MetaFederationEpoch, kept while the region's config is a source,
// MetaFederationCopyEpoch, kept while it is the copy another origin left
// with a spoke, and MetaFederationLineage, syncFederationCapacityMeta). Each is read from the
// region itself over the links (federationStreamInfo): a local mirror does
// not carry the metadata of its source. The regions are read at the same
// time, so a region that does not answer costs one federationProbeTimeout per
// pass.
//
// The epoch of a copy counts only when the region says that the copy follows
// another region than the origin (MetaFederationCopyOf): a copy of the
// origin's own config stands wherever the origin stands, and one that does
// not say whose it is is taken for such a copy, so that it raises nothing.
//
// The reads count for the gate of the mirrors in the pass (pass.ready), as
// the read of decideOldOrigin does: a region already found not reachable in
// the pass is not read again, one that gives no answer or has no capacity
// stream is marked not reachable, and one that answers reachable.
//
// It returns the highest epoch at or above own, the epoch the origin records,
// that a region of the origin's lineage reports, and 0 when no region does;
// unknown lists, in the order of the list, the regions whose capacity source
// did not answer, or was not read for an earlier failure in the pass, or
// answered with the lineage and an epoch that does not parse. A region
// without a capacity source, of another lineage or without one, or whose
// source reports no epoch, has none to count.
func federationKnownEpoch(ctx context.Context, js jetstream.JetStream, cfg *config.FederationConfig, own uint64, lineage string, pass *federationPass) (highest uint64, unknown []string) {
	type answer struct {
		region  string
		skipped bool
		info    *jetstream.StreamInfo
		err     error
	}
	var answers []answer
	for _, region := range cfg.Regions {
		if region == cfg.Origin {
			continue
		}
		up, known := pass.ready[region]
		answers = append(answers, answer{region: region, skipped: known && !up})
	}
	// Each goroutine writes its own answer only; pass is used after Wait.
	var reads sync.WaitGroup
	for i := range answers {
		a := &answers[i]
		if a.skipped {
			continue
		}
		reads.Go(func() {
			a.info, a.err = federationStreamInfo(ctx, js, a.region, bus.FederationCapacityStream(a.region))
		})
	}
	reads.Wait()

	for _, a := range answers {
		if a.skipped {
			unknown = append(unknown, a.region)
			continue
		}
		notFound := errors.Is(a.err, jetstream.ErrStreamNotFound)
		if notFound || federationNoAnswer(a.err) {
			pass.ready[a.region] = false
		} else if a.err == nil {
			pass.ready[a.region] = true
		}
		if notFound {
			continue
		}
		if a.err != nil {
			unknown = append(unknown, a.region)
			continue
		}
		if a.info.Config.Metadata[bus.MetaFederationLineage] != lineage {
			continue
		}
		// The epoch of a source, and that of the copy another origin left
		// with a spoke.
		name := bus.FederationCapacityStream(a.region)
		keys := []string{bus.MetaFederationEpoch}
		if of := a.info.Config.Metadata[bus.MetaFederationCopyOf]; of != "" && of != bus.FederationDomain(cfg.Origin) {
			keys = append(keys, bus.MetaFederationCopyEpoch)
		}
		for _, key := range keys {
			epoch, ok, err := federationMetaEpoch(name, a.info.Config.Metadata, key)
			switch {
			case err != nil:
				unknown = append(unknown, a.region)
			case ok && epoch >= own:
				highest = max(highest, epoch)
			}
		}
	}
	return highest, slices.Compact(unknown)
}

// finishFederationPromotion runs in every reconcile of the origin once the
// packages and the config are sources: repairFederationEpoch, then
// notifyFederationPromotion. A promotion, or a raise of the epoch of an old
// origin taking the role back (raiseFederationEpochIfBack), that a crash or
// an error interrupted is so finished by the next pass, on this leader or the
// next.
func (s *Server) finishFederationPromotion(ctx context.Context, js jetstream.JetStream, region string) error {
	written, err := repairFederationEpoch(ctx, js)
	switch {
	case errors.Is(err, errFederationPointerInvalid):
		s.logInvalidFederationPointer("federation: the config holds no valid pointer, taking it as none", err)
	case err != nil:
		return err
	case written:
		s.logger.Info("federation: wrote the pointer with the epoch of the promotion")
	}
	called, err := notifyFederationPromotion(ctx, js, s.federationPromotionHook, region)
	if called {
		s.logger.Info("federation: the promotion of the origin is done", "region", region)
	}
	return err
}

// repairFederationEpoch raises the epoch of the pointer of the source of the
// config to the epoch its metadata records, when it is below: it
// writes {recorded epoch, version, digest, object} on current once,
// with the revision check of the key, so a leader that takes over after a
// crash finishes the step and a second pass finds nothing to do. It reports
// whether it wrote. No recorded epoch, no pointer, or a pointer already at the
// epoch or above: nothing. A value on current that is no pointer counts as
// none: nothing is written, and the error says so (errFederationPointerInvalid).
func repairFederationEpoch(ctx context.Context, js jetstream.JetStream) (written bool, err error) {
	stream, err := js.Stream(ctx, bus.FederationConfigStream)
	if err != nil {
		return false, fmt.Errorf("reading the stream %s: %w", bus.FederationConfigStream, err)
	}
	recorded, ok, err := federationMetaEpoch(bus.FederationConfigStream, stream.CachedInfo().Config.Metadata, bus.MetaFederationEpoch)
	if err != nil || !ok {
		return false, err
	}
	pointer, revision, err := federationCurrent(ctx, stream)
	if err != nil || pointer == nil || pointer.Epoch >= recorded {
		return false, err
	}

	raised := *pointer
	raised.Epoch = recorded
	value, err := json.Marshal(raised)
	if err != nil {
		return false, fmt.Errorf("encoding the federation pointer: %w", err)
	}
	kv, err := js.KeyValue(ctx, bus.FederationConfigBucket)
	if err != nil {
		return false, fmt.Errorf("opening the bucket %s: %w", bus.FederationConfigBucket, err)
	}
	if _, err := kv.Update(ctx, structs.FederationCurrentKey, value, revision); err != nil {
		return false, fmt.Errorf("writing the federation pointer with the epoch %d: %w", recorded, err)
	}
	return true, nil
}

// notifyFederationPromotion calls the hook once the promotion is done and
// marks it in the metadata of the source of the config. The
// step is done when the pointer's epoch has reached the recorded
// one (repairFederationEpoch), or there is no valid pointer. The hook is
// called, with the recorded epoch and the pointer, when the mark is absent or
// below the recorded epoch; the mark is written after it returns, so a crash
// in between makes the next pass call it again (at least once). It reports
// whether it called the hook.
func notifyFederationPromotion(ctx context.Context, js jetstream.JetStream, hook FederationPromotionHook, region string) (called bool, err error) {
	stream, err := js.Stream(ctx, bus.FederationConfigStream)
	if err != nil {
		return false, fmt.Errorf("reading the stream %s: %w", bus.FederationConfigStream, err)
	}
	meta := stream.CachedInfo().Config.Metadata
	recorded, ok, err := federationMetaEpoch(bus.FederationConfigStream, meta, bus.MetaFederationEpoch)
	if err != nil || !ok {
		return false, err
	}
	notified, ok, err := federationMetaEpoch(bus.FederationConfigStream, meta, bus.MetaFederationPromotionNotified)
	if err != nil {
		return false, err
	}
	if ok && notified >= recorded {
		return false, nil
	}
	pointer, _, err := federationCurrent(ctx, stream)
	switch {
	case errors.Is(err, errFederationPointerInvalid):
		pointer = nil
	case err != nil:
		return false, err
	case pointer != nil && pointer.Epoch < recorded:
		// repairFederationEpoch has not written it yet.
		return false, nil
	}

	hook.FederationOriginPromoted(ctx, region, recorded, pointer)
	err = updateFederationStream(ctx, js, bus.FederationConfigStream, func(c *jetstream.StreamConfig) {
		if c.Metadata == nil {
			c.Metadata = map[string]string{}
		}
		c.Metadata[bus.MetaFederationPromotionNotified] = strconv.FormatUint(recorded, 10)
	})
	return true, err
}
