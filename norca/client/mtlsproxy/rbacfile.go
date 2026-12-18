// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package mtlsproxy

import (
	"cmp"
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

// An app mode mtls service with envoy_rbac gets the intentions of its region
// as an Envoy RBAC file: the client writes RBACFileName into the mtls
// directory of the tasks of the group, and an Envoy the job runs itself loads
// it through extension config discovery (ECDS) as the first network filter of
// its listener:
//
//	{"name": "norca-intentions", "config_discovery": {
//	  "config_source": {"path_config_source": {
//	    "path": "<mtls dir>/rbac.json",
//	    "watched_directory": {"path": "<mtls dir>"}}},
//	  "type_urls": ["type.googleapis.com/envoy.extensions.filters.network.rbac.v3.RBAC"]}}
//
// The file is a DiscoveryResponse with one TypedExtensionConfig named
// RBACResourceName holding a network RBAC filter with the action ALLOW. Per
// service, its policies AND the SNI name consumers send for the service
// (requested_server_name) with the principals the intentions allow, computed
// like the sidecars do (RBACPolicies): a connection for a name no service
// has matches no policy and is refused. The file must exist when Envoy loads
// the listener; it is replaced atomically, and Envoy applies a new version to
// new connections only.
const (
	// RBACResourceName is the name of the extension configuration.
	RBACResourceName = "norca-intentions"

	// RBACFileName is the name of the RBAC file in the mtls directory.
	RBACFileName = "rbac.json"

	typeExtensionConfig = "type.googleapis.com/envoy.config.core.v3.TypedExtensionConfig"

	// rbacStatPrefix is the stat prefix of the RBAC filter.
	rbacStatPrefix = "norca_intentions"
)

// RBACService is a destination service of the RBAC file.
type RBACService struct {
	// Namespace and Service select the intentions of the service.
	Namespace string
	Service   string

	// SNI is the server name the consumers of the service send
	// (ServiceName).
	SNI string
}

// compareRBACServices orders services by namespace, service and SNI name.
func compareRBACServices(a, b RBACService) int {
	return cmp.Or(
		cmp.Compare(a.Namespace, b.Namespace),
		cmp.Compare(a.Service, b.Service),
		cmp.Compare(a.SNI, b.SNI),
	)
}

// RBACFile renders the RBAC file of services from the intentions of their
// namespaces. Before the intentions were read (loaded false) the filter has
// no policy and denies every connection. Equal inputs give identical files,
// whatever their order.
func RBACFile(services []RBACService, intentions []*structs.ServiceIntention, loaded bool) ([]byte, error) {
	sorted := slices.Clone(services)
	slices.SortFunc(sorted, compareRBACServices)
	sorted = slices.Compact(sorted)

	policies := make(map[string]*Policy)
	for _, s := range sorted {
		if s.Service == "" {
			return nil, errors.New("rbac file: a service without a name")
		}
		if s.SNI == "" {
			return nil, fmt.Errorf("rbac file: service %q has no SNI name", s.Service)
		}
		if !loaded {
			continue
		}
		for name, p := range RBACPolicies(intentions, s.Namespace, s.Service) {
			policies[fmt.Sprintf("%s/%s %s", s.Namespace, s.Service, name)] = &Policy{
				Permissions: []map[string]any{{
					"requested_server_name": &StringMatcher{Exact: s.SNI, IgnoreCase: true},
				}},
				Principals: p.Principals,
			}
		}
	}

	filter := map[string]any{
		"@type":       typeRBAC,
		"stat_prefix": rbacStatPrefix,
		"rules": map[string]any{
			"action":   "ALLOW",
			"policies": policies,
		},
	}
	return marshal(discoveryResponse(map[string]any{
		"@type":        typeExtensionConfig,
		"name":         RBACResourceName,
		"typed_config": filter,
	}))
}

// RBACWriterConfig configures an RBACWriter.
type RBACWriterConfig struct {
	Logger hclog.Logger

	// RPC reaches the servers.
	RPC discovery.RPCFunc

	// NodeSecret authenticates the intention reads in the local region.
	NodeSecret func() string

	// Region is the region of the client.
	Region string

	// Namespace is the namespace of the services, whose intentions are
	// read.
	Namespace string

	// Writer writes the RBAC file into the mtls directory of the task.
	Writer *Writer

	// Services are the services of the file; SetServices replaces them.
	Services []RBACService
}

// RBACWriter keeps the RBAC file of a task up to date: it follows the
// intentions of the namespace and writes the file again when they or the
// services change.
type RBACWriter struct {
	cfg        RBACWriterConfig
	logger     hclog.Logger
	intentions *IntentionWatcher

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	notify chan struct{}

	lock     sync.Mutex
	services []RBACService
}

// NewRBACWriter returns a writer; Start starts it.
func NewRBACWriter(cfg RBACWriterConfig) *RBACWriter {
	ctx, cancel := context.WithCancel(context.Background())
	w := &RBACWriter{
		cfg:      cfg,
		logger:   cfg.Logger.Named("envoy_rbac"),
		ctx:      ctx,
		cancel:   cancel,
		notify:   make(chan struct{}, 1),
		services: slices.Clone(cfg.Services),
	}
	w.intentions = NewIntentionWatcher(IntentionWatcherConfig{
		Logger:     w.logger,
		RPC:        cfg.RPC,
		NodeSecret: cfg.NodeSecret,
		Region:     cfg.Region,
		Namespace:  cfg.Namespace,
		OnChange:   w.wake,
	})
	return w
}

// Start starts the intention watch, writes the file and keeps it up to date
// until Stop. Before writing it waits for the first answer of the servers
// until ctx ends, for at most initialWait; without an answer, the file denies
// every connection until the intentions arrive. A done ctx writes the file at
// once, without waiting for the servers.
func (w *RBACWriter) Start(ctx context.Context) error {
	// The watch ends with the blocking query running when the writer is
	// stopped; Stop doesn't wait for it.
	go w.intentions.Run(w.ctx)

	waitCtx, cancel := context.WithTimeout(ctx, initialWait)
	defer cancel()
	select {
	case <-w.intentions.Ready():
	case <-waitCtx.Done():
		const msg = "intentions not available yet, the Envoy RBAC file denies all connections until they are"
		if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			w.logger.Warn(msg)
		} else {
			w.logger.Debug(msg)
		}
	}
	if err := w.write(); err != nil {
		w.Stop()
		return err
	}

	w.wg.Add(1)
	go w.loop()
	return nil
}

// SetServices replaces the services of the file (an in-place update of the
// job) and writes the file again at once. The writer keeps a copy.
func (w *RBACWriter) SetServices(services []RBACService) {
	w.lock.Lock()
	w.services = slices.Clone(services)
	w.lock.Unlock()
	w.wake()
}

// Stop stops the writer and waits for a write in progress; the file stays in
// place.
func (w *RBACWriter) Stop() {
	w.cancel()
	w.wg.Wait()
}

func (w *RBACWriter) wake() {
	select {
	case w.notify <- struct{}{}:
	default:
	}
}

// loop writes the file after every change; a failed write is retried.
func (w *RBACWriter) loop() {
	defer w.wg.Done()
	var retry <-chan time.Time
	failed := false
	for {
		select {
		case <-w.ctx.Done():
			return
		case <-w.notify:
		case <-retry:
		}
		retry = nil
		err := w.write()
		switch {
		case err != nil:
			if !failed {
				w.logger.Error("failed to write the Envoy RBAC file", "error", err)
			}
			retry = time.After(retryMin)
		case failed:
			w.logger.Info("envoy RBAC file written again")
		}
		failed = err != nil
	}
}

// write renders the file and writes it if it changed.
func (w *RBACWriter) write() error {
	intentions, loaded := w.intentions.Intentions()
	w.lock.Lock()
	services := w.services
	w.lock.Unlock()
	b, err := RBACFile(services, intentions, loaded)
	if err != nil {
		return err
	}
	_, err = w.cfg.Writer.Write(map[string][]byte{RBACFileName: b})
	return err
}
