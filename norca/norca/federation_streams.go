// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"errors"
	"fmt"
	"maps"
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

// reconcileFederation makes the streams and buckets this region is the source
// of exist with the replicas of the bus: the object store of the packages and
// the bucket of the config when the region is the origin, the capacity and
// registry stream of the region always. A stream that is a mirror is left
// alone (the promotion turns it into a source) and logged.
func (s *Server) reconcileFederation(ctx context.Context, js jetstream.JetStream, cfg *config.FederationConfig) error {
	if cfg == nil {
		return nil
	}
	region := s.config.Region
	replicas := s.busReplicas()

	var errs []error
	for _, spec := range bus.FederationStreamSpecs(cfg.Origin, cfg.Regions) {
		if spec.SourceRegion != region {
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
