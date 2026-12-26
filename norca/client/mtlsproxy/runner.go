// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package mtlsproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/client/discovery"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
)

// The files the mtls hook writes into the mtls directory of the task.
const (
	certFile   = "cert.pem"
	keyFile    = "key.pem"
	bundleFile = "bundle.pem"
)

var (
	// defaultInterval is how often the runner renders the configuration
	// from its in-memory state. The catalog and the intentions are kept up
	// to date by blocking queries, so a change reaches Envoy within about
	// one interval.
	defaultInterval = time.Second

	// initialWait bounds how long Start waits for the first answers of the
	// servers before it writes the first configuration.
	initialWait = 10 * time.Second

	// lookupWait bounds the first lookup of a service in later renders.
	lookupWait = 2 * time.Second

	// blockingWait is the wait time of the blocking queries.
	blockingWait = 5 * time.Minute

	retryMin = time.Second
	retryMax = 30 * time.Second
)

// RunnerConfig configures a Runner.
type RunnerConfig struct {
	Logger hclog.Logger

	// RPC reaches the servers.
	RPC discovery.RPCFunc

	// CatalogToken returns the token of the catalog reads.
	CatalogToken func() string

	// NodeSecret authenticates the intention reads in the local region.
	NodeSecret func() string

	// Region is the region of the client.
	Region string

	// Datacenter is the datacenter of the client. An upstream service whose
	// discovery block prefers the datacenter is reached at its instances in
	// this datacenter first, as the DNS and the service lookups select them.
	Datacenter string

	// CertDir is the mtls directory of the task, with the workload
	// certificate, its key and the trust bundle.
	CertDir string

	// AllocDir is the directory of the allocation, above CertDir, as in Writer.
	AllocDir string

	// Writer writes the configuration files. The runner owns its directory
	// and sets PruneEndpoints.
	Writer *Writer

	// Sidecar is the configuration to keep up to date; its intentions and
	// the endpoints of its upstreams, the instances of the upstream services
	// in the region, are filled in by the runner. SetUpstreams replaces its
	// upstreams.
	Sidecar *Sidecar

	// Interval overrides defaultInterval.
	Interval time.Duration
}

// Runner keeps the Envoy configuration of a sidecar up to date: it follows
// the trust bundle and certificate files, the intentions of the namespace
// (an IntentionWatcher) and the instances of the upstream services (the
// catalog cache of the client discovery package), renders the configuration
// once per interval and writes the files that changed.
type Runner struct {
	cfg    RunnerConfig
	logger hclog.Logger
	cache  *discovery.Cache

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	notify chan struct{}

	// intentions follows the intentions of the namespace of the sidecar.
	intentions *IntentionWatcher

	lock sync.Mutex
	// upstreams are the upstreams of the sidecar: those of cfg.Sidecar,
	// replaced by SetUpstreams.
	upstreams []Upstream
	endpoints map[discovery.Key][]Endpoint

	identity    *Identity
	identityRaw [3][]byte
	lastErr     string
}

// NewRunner returns a runner; Start starts it.
func NewRunner(cfg RunnerConfig) *Runner {
	if cfg.Interval == 0 {
		cfg.Interval = defaultInterval
	}
	if cfg.Writer != nil {
		// the files of removed upstreams go away with them
		cfg.Writer.PruneEndpoints = true
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &Runner{
		cfg:       cfg,
		logger:    cfg.Logger.Named("mtls_proxy"),
		ctx:       ctx,
		cancel:    cancel,
		notify:    make(chan struct{}, 1),
		endpoints: make(map[discovery.Key][]Endpoint),
	}
	if cfg.Sidecar != nil {
		r.upstreams = slices.Clone(cfg.Sidecar.Upstreams)
		r.intentions = NewIntentionWatcher(IntentionWatcherConfig{
			Logger:     r.logger,
			RPC:        cfg.RPC,
			NodeSecret: cfg.NodeSecret,
			Region:     cfg.Region,
			Namespace:  cfg.Sidecar.Namespace,
			OnChange:   r.wake,
		})
	}
	r.cache = discovery.NewCache(cfg.Logger, cfg.RPC, cfg.CatalogToken)
	return r
}

// SetUpstreams replaces the upstreams of the sidecar (an in-place update of
// the job) and wakes the render loop, which renders the configuration at once
// instead of at the next interval: the listeners and clusters of new
// upstreams are added, those of removed upstreams go away, the others stay.
// The runner keeps a copy of the list.
func (r *Runner) SetUpstreams(upstreams []Upstream) {
	r.lock.Lock()
	r.upstreams = slices.Clone(upstreams)
	r.lock.Unlock()
	r.wake()
}

// Start starts the watches, writes the first configuration (waiting up to
// initialWait for the servers, so the first connections find their
// endpoints and intentions) and keeps it up to date until Stop.
func (r *Runner) Start(ctx context.Context) error {
	if r.cfg.Sidecar == nil {
		return errors.New("nothing to configure")
	}
	// The watch ends with the blocking query running when the runner is
	// stopped; Stop doesn't wait for it.
	go r.intentions.Run(r.ctx)

	waitCtx, cancel := context.WithTimeout(ctx, initialWait)
	defer cancel()
	select {
	case <-r.intentions.Ready():
	case <-waitCtx.Done():
		r.logger.Warn("intentions not available yet, denying all inbound connections until they are")
	}
	if err := r.render(waitCtx); err != nil {
		r.Stop()
		return err
	}

	r.wg.Add(1)
	go r.loop()
	return nil
}

// Stop stops the runner and waits for a render in progress; the files stay
// in place.
func (r *Runner) Stop() {
	r.cancel()
	r.cache.Stop()
	r.wg.Wait()
}

func (r *Runner) loop() {
	defer r.wg.Done()
	ticker := time.NewTicker(r.cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-ticker.C:
		case <-r.notify:
		}
		ctx, cancel := context.WithTimeout(r.ctx, lookupWait)
		err := r.render(ctx)
		cancel()
		r.lock.Lock()
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if msg != r.lastErr {
			if err != nil {
				r.logger.Error("failed to update the Envoy configuration", "error", err)
			} else {
				r.logger.Info("envoy configuration updated again")
			}
			r.lastErr = msg
		}
		r.lock.Unlock()
	}
}

func (r *Runner) wake() {
	select {
	case r.notify <- struct{}{}:
	default:
	}
}

// render computes the configuration and writes what changed.
func (r *Runner) render(ctx context.Context) error {
	id, err := r.readIdentity()
	if err != nil {
		return err
	}
	s := *r.cfg.Sidecar
	s.Intentions, _ = r.intentions.Intentions()
	r.lock.Lock()
	upstreams := r.upstreams
	r.lock.Unlock()
	s.Upstreams = make([]Upstream, len(upstreams))
	for i, u := range upstreams {
		u.Endpoints = r.lookup(ctx, discovery.Key{Region: r.cfg.Region, Namespace: u.Namespace, Name: u.Service})
		s.Upstreams[i] = u
	}
	files, err := s.Files(id)
	if err != nil {
		return err
	}
	changed, err := r.cfg.Writer.Write(files)
	if changed && err == nil {
		r.logger.Debug("wrote the Envoy configuration")
	}
	return err
}

// lookup returns the healthy mTLS instances of a service, selected by the
// topology preference of the service. If the catalog can't answer in time,
// the last known endpoints are kept.
func (r *Runner) lookup(ctx context.Context, key discovery.Key) []Endpoint {
	regs, d, err := r.cache.Get(ctx, key)
	if err != nil {
		r.lock.Lock()
		defer r.lock.Unlock()
		return r.endpoints[key]
	}
	endpoints := SelectEndpoints(regs, d, structs.Topology{Region: r.cfg.Region, Datacenter: r.cfg.Datacenter})
	r.lock.Lock()
	r.endpoints[key] = endpoints
	r.lock.Unlock()
	return endpoints
}

// upstreamModes are the mtls modes of the registrations an upstream connects
// to: the instances of services that accept mTLS.
var upstreamModes = []string{structs.MTLSModeApp, structs.MTLSModeSidecar}

// SelectEndpoints returns the addresses of the discoverable registrations of
// services that accept mTLS (mtls mode meta app or sidecar), selected by the
// topology preference d of the service relative to near, the topology of the
// client, as structs.SelectByTopology selects them. The preference counts
// only the instances that accept mTLS.
func SelectEndpoints(regs []*structs.ServiceRegistration, d *structs.ServiceDiscovery, near structs.Topology) []Endpoint {
	var usable []*structs.ServiceRegistration
	for _, reg := range discovery.Eligible(regs, discovery.Query{}) {
		mode := reg.Meta[structs.MTLSServiceMetaKey]
		if !slices.Contains(upstreamModes, mode) || reg.Address == "" || reg.Port <= 0 {
			continue
		}
		usable = append(usable, reg)
	}
	var out []Endpoint
	for _, reg := range structs.SelectByTopology(usable, near, d) {
		out = append(out, Endpoint{Address: reg.Address, Port: reg.Port})
	}
	return out
}

// readIdentity reads the files of the mtls hook, parsing the bundle only
// when it changed.
func (r *Runner) readIdentity() (*Identity, error) {
	var raw [3][]byte
	dir, err := openDir(r.cfg.AllocDir, r.cfg.CertDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read the workload certificate: %w", err)
	}
	defer dir.Close()
	// The certificate and its key are one set of files: read from the same
	// version, so a renewal between the reads doesn't mix two pairs.
	pair, err := readFileSet(dir, certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read the workload certificate: %w", err)
	}
	raw[0], raw[1] = pair[0], pair[1]
	if raw[2], err = dir.ReadFile(bundleFile); err != nil {
		return nil, fmt.Errorf("failed to read the workload certificate: %w", err)
	}
	r.lock.Lock()
	defer r.lock.Unlock()
	if r.identity != nil && bytes.Equal(raw[0], r.identityRaw[0]) &&
		bytes.Equal(raw[1], r.identityRaw[1]) && bytes.Equal(raw[2], r.identityRaw[2]) {
		return r.identity, nil
	}
	bundles, err := ParseBundle(raw[2])
	if err != nil {
		return nil, err
	}
	r.identity = &Identity{CertPEM: raw[0], KeyPEM: raw[1], Bundles: bundles}
	r.identityRaw = raw
	return r.identity, nil
}
