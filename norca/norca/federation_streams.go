// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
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
func (s *Server) federationLeader(stopCh chan struct{}) {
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
		if err := s.reconcileFederation(ctx, js, s.federationConfig()); err != nil {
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
// capacity and registry stream of the region always. A stream that is a
// mirror there is left alone (the promotion turns it into a source) and
// logged.
//
// Every other stream of the list is a mirror of the stream of its source's
// region (ensureFederationMirror): in a spoke the packages and the config of
// the origin, in every region the capacity and registry streams of every
// other region of the list. A capacity or registry mirror of a region the
// list no longer names is deleted. Only the block decides: a region that is
// down, or gone from Serf, keeps its mirrors.
func (s *Server) reconcileFederation(ctx context.Context, js jetstream.JetStream, cfg *config.FederationConfig) error {
	if cfg == nil {
		return nil
	}
	region := s.config.Region
	replicas := s.busReplicas()
	specs := bus.FederationStreamSpecs(cfg.Origin, cfg.Regions)

	// One probe per region and pass, and only for a mirror to be made.
	ready := map[string]bool{}
	sourceReady := func(source string) bool {
		up, ok := ready[source]
		if !ok {
			err := federationProbeRegion(ctx, js, source)
			up = err == nil
			ready[source] = up
			if !up {
				s.logger.Debug("federation: the sources of the region are not reachable yet, its mirrors wait",
					"region", source, "error", err)
			}
		}
		return up
	}

	var errs []error
	for _, spec := range specs {
		if spec.SourceRegion != region {
			if err := s.ensureFederationMirror(ctx, js, spec, replicas, sourceReady); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		_, err := ensureFederationSource(ctx, js, spec, replicas)
		switch {
		case errors.Is(err, errFederationMirror):
			s.logger.Warn("federation: the stream is still a mirror, leaving it to the promotion", "stream", spec.Name)
		case err != nil:
			errs = append(errs, err)
		}
	}
	if err := s.deleteDroppedFederationMirrors(ctx, js, specs); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// ensureFederationSource creates the source stream of spec when it is
// missing, and sets its replicas when they differ. A new KV_fed-config gets
// the epoch 1 in its metadata, and the mark that its promotion needs no
// notice: the epoch of a publish always comes from the metadata. A stream that
// is a mirror is returned with errFederationMirror.
func ensureFederationSource(ctx context.Context, js jetstream.JetStream, spec bus.FederationStreamSpec, replicas int) (jetstream.Stream, error) {
	stream, err := js.Stream(ctx, spec.Name)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		cfg := spec.SourceConfig(replicas)
		if spec.Name == bus.FederationConfigStream {
			cfg.Metadata = map[string]string{
				bus.MetaFederationEpoch:             "1",
				bus.MetaFederationPromotionNotified: "1",
			}
		}
		stream, err = js.CreateStream(ctx, cfg)
		if err != nil {
			return nil, fmt.Errorf("creating the federation stream %s: %w", spec.Name, err)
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
	if cfg.Replicas != replicas {
		err = updateFederationStream(ctx, js, spec.Name, func(c *jetstream.StreamConfig) {
			c.Replicas = replicas
		})
		if err != nil {
			return nil, err
		}
	}
	return stream, nil
}

// ensureFederationMirror makes the stream of spec a mirror of the stream of
// that name in the domain of spec.SourceRegion, with the given replicas. A
// mirror that follows that source only gets its replicas set.
//
// A missing mirror is made only once sourceReady reports that the sources of
// the source's region are reachable over the links (federationProbeRegion).
// Made before that, it would sit in NATS's wait for its consumer (30 s) or in
// its back-off after a failed setup (up to 2 minutes); made after, NATS keeps
// it following, also across a link that drops and comes back. NATS can't
// point a mirror at another source, so a mirror that follows another domain
// or stream is deleted and made again, under the same gate. A stream that is
// a source where the mirror belongs is left alone and logged: dropping a
// source is the origin change.
func (s *Server) ensureFederationMirror(ctx context.Context, js jetstream.JetStream, spec bus.FederationStreamSpec, replicas int, sourceReady func(region string) bool) error {
	stream, err := js.Stream(ctx, spec.Name)
	if err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
		return fmt.Errorf("reading the federation stream %s: %w", spec.Name, err)
	}
	var stale *jetstream.StreamSource
	if err == nil {
		info := stream.CachedInfo()
		switch {
		case federationMirrorOK(info, spec):
			if info.Config.Replicas == replicas {
				return nil
			}
			return updateFederationStream(ctx, js, spec.Name, func(c *jetstream.StreamConfig) {
				c.Replicas = replicas
			})
		case info.Config.Mirror == nil:
			s.logger.Warn("federation: the stream is a source where a mirror belongs, leaving it to the origin change",
				"stream", spec.Name, "source_region", spec.SourceRegion)
			return nil
		}
		stale = info.Config.Mirror
	}

	if !sourceReady(spec.SourceRegion) {
		return nil
	}
	if stale != nil {
		var prefix string
		if stale.External != nil {
			prefix = stale.External.APIPrefix
		}
		s.logger.Info("federation: replacing a mirror that follows another source",
			"stream", spec.Name, "mirrors", stale.Name, "api_prefix", prefix, "source_region", spec.SourceRegion)
		if err := js.DeleteStream(ctx, spec.Name); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
			return fmt.Errorf("deleting the federation mirror %s: %w", spec.Name, err)
		}
	}
	if _, err := js.CreateStream(ctx, spec.MirrorConfig(replicas)); err != nil {
		return fmt.Errorf("creating the federation mirror %s: %w", spec.Name, err)
	}
	s.logger.Info("federation: mirror created", "stream", spec.Name, "source_region", spec.SourceRegion)
	return nil
}

// federationMirrorOK reports whether the stream follows the source of spec:
// it mirrors the stream of that name with the API prefix of the domain of the
// source's region, $JS.<FederationDomain(SourceRegion)>.API, which is what
// nats.go makes of StreamSource.Domain and what the server keeps.
func federationMirrorOK(info *jetstream.StreamInfo, spec bus.FederationStreamSpec) bool {
	m := info.Config.Mirror
	return m != nil && m.Name == spec.Name && m.External != nil &&
		m.External.APIPrefix == "$JS."+bus.FederationDomain(spec.SourceRegion)+".API"
}

// federationProbeTimeout bounds one read of a stream of another region.
const federationProbeTimeout = 2 * time.Second

// federationStreamInfo reads the info of a stream of another region over the
// federation links: the request $JS.<FederationDomain(region)>.API.STREAM.INFO.<stream>,
// which the link grant allows, exact and read-only, for FED_CAPACITY_<r> and
// FED_REGISTRY_<r> only. js must use a connection of ConnectFederation: its
// replies come back on _NORCA_FED_INBOX.<own region>, which the links carry.
// The request reaches the region through whichever server of this region and
// of the hub holds a link. The errors keep their cause in the chain: a stream
// that is not made yet is jetstream.ErrStreamNotFound, any other answer of the
// region's JetStream API that is an error a *jetstream.APIError, and no answer
// within federationProbeTimeout nats.ErrNoResponders (nobody serves the
// domain) or the deadline of the context.
//
// It is the probe of the mirrors (federationProbeRegion) and the read of a
// source's metadata.
func federationStreamInfo(ctx context.Context, js jetstream.JetStream, region, stream string) (*jetstream.StreamInfo, error) {
	remote, err := jetstream.NewWithDomain(js.Conn(), bus.FederationDomain(region))
	if err != nil {
		return nil, fmt.Errorf("reading the stream %s of the region %s: %w", stream, region, err)
	}
	ctx, cancel := context.WithTimeout(ctx, federationProbeTimeout)
	defer cancel()
	st, err := remote.Stream(ctx, stream)
	if err != nil {
		return nil, fmt.Errorf("reading the stream %s of the region %s: %w", stream, region, err)
	}
	return st.CachedInfo(), nil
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
//   - Any other answer of the JetStream API: the path is up, the gate opens.
//   - No answer (no responders, a timeout): the gate stays closed.
//
// The local list of links can't tell: a server of the hub without the link of
// a region still reaches it through the server of the hub that has it.
func federationProbeRegion(ctx context.Context, js jetstream.JetStream, region string) error {
	_, err := federationStreamInfo(ctx, js, region, bus.FederationCapacityStream(region))
	var answer *jetstream.APIError
	if err == nil || (errors.As(err, &answer) && !errors.Is(err, jetstream.ErrStreamNotFound)) {
		return nil
	}
	return err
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
	stream, err := js.Stream(ctx, name)
	if err != nil {
		return fmt.Errorf("reading the federation stream %s: %w", name, err)
	}
	info, err := stream.Info(ctx)
	if err != nil {
		return fmt.Errorf("reading the federation stream %s: %w", name, err)
	}
	cfg := info.Config
	cfg.Metadata = maps.Clone(cfg.Metadata)
	change(&cfg)
	if _, err := js.UpdateStream(ctx, cfg); err != nil {
		return fmt.Errorf("updating the federation stream %s: %w", name, err)
	}
	return nil
}
