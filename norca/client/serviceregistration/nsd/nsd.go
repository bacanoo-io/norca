// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package nsd

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/checks/checkstore"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-multierror"
)

type ServiceRegistrationHandler struct {
	log hclog.Logger
	cfg *ServiceRegistrationHandlerCfg

	// checkWatcher watches checks of services in the Nomad service provider,
	// and restarts associated tasks in accordance with their check_restart block.
	checkWatcher serviceregistration.CheckWatcher

	// registrationEnabled tracks whether this handler is enabled for
	// registrations. This is needed as it's possible a client has its config
	// changed whilst allocations using this provider are running on it. In
	// this situation we need to be able to deregister services, but disallow
	// registering new ones.
	registrationEnabled bool

	// shutDownCh coordinates shutting down the handler and any long-running
	// processes, such as the RPC retry.
	shutDownCh chan struct{}

	// readiness maintains the Ready state of the registrations according to
	// their startup and readiness checks.
	readiness *readinessTracker

	// registered are the registrations of the running workloads, as sent to
	// the servers, by ID; Reassert sends them again. regLock is held while
	// they are sent, so a reassertion never overtakes a newer registration
	// or a removal of a workload.
	regLock    sync.Mutex
	registered map[string]*structs.ServiceRegistration

	// deleteRetry bounds the retries of a failed deletion
	deleteRetry deleteRetrySchedule
}

// ServiceRegistrationHandlerCfg holds critical information used during the
// normal process of the ServiceRegistrationHandler. It is used to keep the
// NewServiceRegistrationHandler function signature small and easy to modify.
type ServiceRegistrationHandlerCfg struct {

	// Enabled tracks whether this client feature is enabled.
	Enabled bool

	// Datacenter, NodeID, and Region are all properties of the Nomad client
	// and are used to perform RPC requests.
	Datacenter string
	NodeID     string
	Region     string

	// NodeSecret is the secret ID of the node and is used to authenticate RPC
	// requests.
	NodeSecret string

	// RPCFn is the client RPC function which is used to perform client to
	// server service registration RPC calls. This RPC function has basic retry
	// functionality.
	RPCFn func(method string, args, resp interface{}) error

	// CheckWatcher watches checks of services in the Nomad service provider,
	// and restarts associated tasks in accordance with their check_restart block.
	CheckWatcher serviceregistration.CheckWatcher

	// CheckStore holds the results of the Nomad service checks. It is used to
	// compute the Ready state of registrations; if nil, every registration
	// is ready.
	CheckStore checkstore.Shim
}

// NewServiceRegistrationHandler returns a ready to use
// ServiceRegistrationHandler which implements the serviceregistration.Handler
// interface.
func NewServiceRegistrationHandler(log hclog.Logger, cfg *ServiceRegistrationHandlerCfg) serviceregistration.Handler {
	go cfg.CheckWatcher.Run(context.TODO())
	s := &ServiceRegistrationHandler{
		cfg:                 cfg,
		log:                 log.Named("service_registration.nomad"),
		registrationEnabled: cfg.Enabled,
		checkWatcher:        cfg.CheckWatcher,
		shutDownCh:          make(chan struct{}),
		registered:          make(map[string]*structs.ServiceRegistration),
		deleteRetry:         defaultDeleteRetry,
	}
	if cfg.CheckStore != nil {
		s.readiness = newReadinessTracker(s.log, cfg.CheckStore, s.upsert)
		go s.readiness.run(s.shutDownCh)
	}
	return s
}

func (s *ServiceRegistrationHandler) RegisterWorkload(workload *serviceregistration.WorkloadServices) error {
	// Check whether we are enabled or not first. Hitting this likely means
	// there is a bug within the implicit constraint, or process using it, as
	// that should guard ever placing an allocation on this client.
	if !s.registrationEnabled {
		return errors.New(`service registration provider "nomad" not enabled`)
	}

	// Collect all errors generating service registrations.
	var mErr multierror.Error

	registrations := make([]*structs.ServiceRegistration, len(workload.Services))

	// Iterate over the services and generate a hydrated registration object for
	// each. All services are part of a single allocation, therefore we cannot
	// have one failure without all becoming a failure.
	for i, serviceSpec := range workload.Services {
		serviceRegistration, err := s.generateNomadServiceRegistration(serviceSpec, workload)
		if err != nil {
			mErr.Errors = append(mErr.Errors, err)
		} else if mErr.ErrorOrNil() == nil {
			registrations[i] = serviceRegistration
		}
	}

	// If we generated any errors, return this to the caller.
	if err := mErr.ErrorOrNil(); err != nil {
		return err
	}

	// Service registrations look ok; startup check watchers as specified. The
	// astute observer may notice the services are not actually registered yet -
	// this is the same as the Consul flow so hopefully things just work out.
	serviceregistration.ForEachCheck(workload.Services, func(service *structs.Service, check *structs.ServiceCheck) {
		if check.TriggersRestarts() {
			checkID := string(structs.NomadCheckID(workload.AllocInfo.AllocID, workload.AllocInfo.Group, service, check))
			s.checkWatcher.Watch(workload.AllocInfo.AllocID, workload.Name(), checkID, check, workload.Restarter)
		}
	})

	s.regLock.Lock()
	defer s.regLock.Unlock()

	// Set the Ready state of the registrations, and keep it up to date for
	// those with startup or readiness checks.
	done := s.readiness.track(workload, registrations)

	err := s.upsert(registrations)
	done(err)
	if err == nil {
		for _, reg := range registrations {
			s.registered[reg.ID] = reg.Copy()
		}
	}
	return err
}

// Reassert sends the registrations of the running workloads to the servers
// again. The servers delete the registrations of a node they mark down; the
// client calls this when its heartbeat brings the node back, so the services
// of its running allocations are found again. A registration followed by the
// readiness tracker is sent with its current health.
func (s *ServiceRegistrationHandler) Reassert() error {
	s.regLock.Lock()
	defer s.regLock.Unlock()

	if len(s.registered) == 0 {
		return nil
	}
	current, release := s.readiness.hold()
	defer release()

	regs := make([]*structs.ServiceRegistration, 0, len(s.registered))
	for id, reg := range s.registered {
		if tracked, ok := current(id); ok {
			reg = tracked
		}
		regs = append(regs, reg.Copy())
	}
	return s.upsert(regs)
}

// upsert sends the service registrations to the servers.
func (s *ServiceRegistrationHandler) upsert(registrations []*structs.ServiceRegistration) error {
	args := structs.ServiceRegistrationUpsertRequest{
		Services: registrations,
		WriteRequest: structs.WriteRequest{
			Region:    s.cfg.Region,
			AuthToken: s.cfg.NodeSecret,
		},
	}

	var resp structs.ServiceRegistrationUpsertResponse

	return s.cfg.RPCFn(structs.ServiceRegistrationUpsertRPCMethod, &args, &resp)
}

// RemoveWorkload iterates the services and removes them from the service
// registration state.
//
// This function works regardless of whether the client has this feature
// enabled. This covers situations where the feature is disabled, yet still has
// allocations which, when stopped need their registrations removed.
func (s *ServiceRegistrationHandler) RemoveWorkload(workload *serviceregistration.WorkloadServices) {
	wg := new(sync.WaitGroup)
	wg.Add(len(workload.Services))

	for _, serviceSpec := range workload.Services {
		go s.removeWorkload(wg, workload, serviceSpec)
	}

	// wait for all workload removals to complete
	wg.Wait()
}

func (s *ServiceRegistrationHandler) removeWorkload(
	wg *sync.WaitGroup,
	workload *serviceregistration.WorkloadServices,
	serviceSpec *structs.Service,
) {
	// unblock wait group when we are done
	defer wg.Done()

	// Stop check watcher
	//
	// todo(shoenig) - shouldn't we only unwatch checks for the given serviceSpec ?
	for _, service := range workload.Services {
		for _, check := range service.Checks {
			checkID := string(structs.NomadCheckID(workload.AllocInfo.AllocID, workload.AllocInfo.Group, service, check))
			s.checkWatcher.Unwatch(checkID)
		}
	}

	// Generate the consistent ID for this service, so we know what to remove.
	id := serviceregistration.MakeAllocServiceID(workload.AllocInfo.AllocID, workload.Name(), serviceSpec)

	// Stop maintaining the Ready state of the registration, and leave it out
	// of the reassertions
	s.readiness.untrack(id)
	s.regLock.Lock()
	delete(s.registered, id)
	s.regLock.Unlock()

	deleteArgs := structs.ServiceRegistrationDeleteByIDRequest{
		ID: id,
		WriteRequest: structs.WriteRequest{
			Region:    s.cfg.Region,
			Namespace: workload.ProviderNamespace,
			AuthToken: s.cfg.NodeSecret,
		},
	}

	err := s.deleteRegistration(&deleteArgs)
	if err == nil {
		return
	}

	// The Nomad API exposes service registration deletion to handle
	// orphaned service registrations. In the event a service is removed
	// accidentally that is still running, we will hit this error when we
	// eventually want to remove it. We therefore want to handle this,
	// while ensuring the operator can see.
	if strings.Contains(err.Error(), "service registration not found") {
		s.log.Info("attempted to delete non-existent service registration",
			"service_id", id, "namespace", workload.ProviderNamespace)
		return
	}

	// Try again in the background, so the stop of the allocation does not
	// wait for the servers. Should the tries run out, the leader removes the
	// registration of the stopped allocation in its sweep.
	s.log.Warn("failed to delete service registration, retrying",
		"error", err, "service_id", id, "namespace", workload.ProviderNamespace)
	go s.retryDeleteRegistration(&deleteArgs, s.deleteRetry)
}

// deleteRegistration deletes a registration on the servers.
func (s *ServiceRegistrationHandler) deleteRegistration(args *structs.ServiceRegistrationDeleteByIDRequest) error {
	var resp structs.ServiceRegistrationDeleteByIDResponse
	return s.cfg.RPCFn(structs.ServiceRegistrationDeleteByIDRPCMethod, args, &resp)
}

// deleteRetrySchedule bounds the retries of a failed deletion.
type deleteRetrySchedule struct {
	base, limit time.Duration
	tries       int
}

// defaultDeleteRetry retries 5 times, 1, 2, 4, 8 and 16 seconds apart.
var defaultDeleteRetry = deleteRetrySchedule{base: time.Second, limit: 16 * time.Second, tries: 5}

// retryDeleteRegistration retries a deletion with a backoff until it
// succeeds, the registration is gone, the tries run out or the handler shuts
// down.
func (s *ServiceRegistrationHandler) retryDeleteRegistration(args *structs.ServiceRegistrationDeleteByIDRequest, sched deleteRetrySchedule) {
	for attempt := 0; attempt < sched.tries; attempt++ {
		timer := time.NewTimer(helper.Backoff(sched.base, sched.limit, uint64(attempt)))
		select {
		case <-s.shutDownCh:
			timer.Stop()
			return
		case <-timer.C:
		}
		err := s.deleteRegistration(args)
		if err == nil || strings.Contains(err.Error(), "service registration not found") {
			return
		}
		s.log.Warn("failed to delete service registration",
			"error", err, "service_id", args.ID, "namespace", args.Namespace, "attempt", attempt+1)
	}
	s.log.Error("failed to delete service registration, leaving it to the servers",
		"service_id", args.ID, "namespace", args.Namespace)
}

func (s *ServiceRegistrationHandler) UpdateWorkload(old, new *serviceregistration.WorkloadServices) error {

	// Overwrite the workload with the deduplicated versions.
	old, new = s.dedupUpdatedWorkload(old, new)

	// Use the register error as an update protection and only ever deregister
	// when this has completed successfully. In the event of an error, we can
	// return this to the caller stack without modifying state in a weird half
	// manner.
	if len(new.Services) > 0 {
		if err := s.RegisterWorkload(new); err != nil {
			return err
		}
	}

	if len(old.Services) > 0 {
		s.RemoveWorkload(old)
	}

	return nil
}

// dedupUpdatedWorkload works through the request old and new workload to
// return a deduplicated set of services.
//
// This is within its own function to make testing easier.
func (s *ServiceRegistrationHandler) dedupUpdatedWorkload(
	oldWork, newWork *serviceregistration.WorkloadServices) (
	*serviceregistration.WorkloadServices, *serviceregistration.WorkloadServices) {

	// Create copies of the old and new workload services. These specifically
	// ignore the services array so this can be populated as the function
	// decides what is needed.
	oldCopy := oldWork.Copy()
	oldCopy.Services = make([]*structs.Service, 0)

	newCopy := newWork.Copy()
	newCopy.Services = make([]*structs.Service, 0)

	// Generate and populate a mapping of the new service registration IDs.
	newIDs := make(map[string]*structs.Service, len(newWork.Services))

	for _, s := range newWork.Services {
		newIDs[serviceregistration.MakeAllocServiceID(newWork.AllocInfo.AllocID, newWork.Name(), s)] = s
	}

	// Iterate through the old services in order to identify whether they can
	// be modified solely via upsert, or whether they need to be deleted.
	for _, oldService := range oldWork.Services {

		// Generate the service ID of the old service. If this is not found
		// within the new mapping then we need to remove it.
		oldID := serviceregistration.MakeAllocServiceID(oldWork.AllocInfo.AllocID, oldWork.Name(), oldService)
		newSvc, ok := newIDs[oldID]
		if !ok {
			oldCopy.Services = append(oldCopy.Services, oldService)
			continue
		}

		// Add the new service into the array for upserting and remove its
		// entry for the map. Doing it here is efficient as we are already
		// inside a loop.
		//
		// There isn't much point in hashing the old/new services as we would
		// still need to ensure the service has previously been registered
		// before discarding it from future RPC calls. The Nomad state handles
		// performing the diff gracefully, therefore this will still be a
		// single RPC.
		newCopy.Services = append(newCopy.Services, newSvc)
		delete(newIDs, oldID)
	}

	// Iterate the remaining new IDs to add them to the registration array. It
	// catches any that didn't get added via the previous loop.
	for _, newSvc := range newIDs {
		newCopy.Services = append(newCopy.Services, newSvc)
	}

	return oldCopy, newCopy
}

// AllocRegistrations is currently a noop implementation as the Nomad provider
// does not support health check which is the sole subsystem caller of this
// function.
func (s *ServiceRegistrationHandler) AllocRegistrations(_ string) (*serviceregistration.AllocRegistration, error) {
	return nil, nil
}

// UpdateTTL is currently a noop implementation as the Nomad provider does not
// support health check which is the sole subsystem caller of this function.
func (s *ServiceRegistrationHandler) UpdateTTL(_, _, _, _ string) error {
	return nil
}

// Shutdown is used to initiate shutdown of the handler. This is specifically
// used to exit any routines running retry functions without leaving them
// orphaned.
func (s *ServiceRegistrationHandler) Shutdown() { close(s.shutDownCh) }

// generateNomadServiceRegistration is a helper to build the Nomad specific
// registration object on a per-service basis.
func (s *ServiceRegistrationHandler) generateNomadServiceRegistration(
	serviceSpec *structs.Service, workload *serviceregistration.WorkloadServices) (*structs.ServiceRegistration, error) {

	// Service address modes default to auto.
	addrMode := serviceSpec.AddressMode
	if addrMode == "" {
		addrMode = structs.AddressModeAuto
	}

	// Determine the address to advertise based on the mode. The service of a
	// native mTLS sidecar is reached through the inbound listener of its
	// Envoy sidecar, never directly.
	portLabel := serviceSpec.PortLabel
	if serviceSpec.MTLS.IsSidecar() {
		portLabel = structs.MTLSProxyPortLabel(serviceSpec.Name)
	}
	netStatus, err := workload.NetworkStatus.ForAddressFamily(serviceSpec.AddressFamily)
	if err != nil {
		return nil, fmt.Errorf("unable to get address for service %q: %v", serviceSpec.Name, err)
	}
	ip, port, err := serviceregistration.GetAddress(
		serviceSpec.Address, addrMode, portLabel, workload.Networks,
		workload.DriverNetwork, workload.Ports, netStatus)
	if err != nil {
		return nil, fmt.Errorf("unable to get address for service %q: %v", serviceSpec.Name, err)
	}

	// Build the tags to use for this registration which is a result of whether
	// this is a canary, or not.
	var tags []string

	if workload.Canary && len(serviceSpec.CanaryTags) > 0 {
		tags = make([]string, len(serviceSpec.CanaryTags))
		copy(tags, serviceSpec.CanaryTags)
	} else {
		tags = make([]string, len(serviceSpec.Tags))
		copy(tags, serviceSpec.Tags)
	}

	// Like the tags, the meta of canaries is their canary meta if set.
	meta := serviceSpec.Meta
	if workload.Canary && len(serviceSpec.CanaryMeta) > 0 {
		meta = serviceSpec.CanaryMeta
	}

	// The registrations of mtls services carry their mode, so gateways know
	// which registrations accept mTLS connections.
	meta = maps.Clone(meta)
	if serviceSpec.MTLS != nil {
		if meta == nil {
			meta = make(map[string]string, 1)
		}
		mode := serviceSpec.MTLS.Mode
		if mode == "" {
			mode = structs.MTLSModeApp
		}
		meta[structs.MTLSServiceMetaKey] = mode
	}

	return &structs.ServiceRegistration{
		ID:          serviceregistration.MakeAllocServiceID(workload.AllocInfo.AllocID, workload.Name(), serviceSpec),
		ServiceName: serviceSpec.Name,
		NodeID:      s.cfg.NodeID,
		JobID:       workload.AllocInfo.JobID,
		AllocID:     workload.AllocInfo.AllocID,
		Namespace:   workload.ProviderNamespace,
		Datacenter:  s.cfg.Datacenter,
		Tags:        tags,
		Address:     ip,
		Port:        port,
		Meta:        meta,
		Discovery:   serviceSpec.Discovery.Copy(),
	}, nil
}
