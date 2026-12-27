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

	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/checks/checkstore"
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

	// shutDownCh ends the loop of the registry.
	shutDownCh chan struct{}

	// registry holds what the servers should have of the running workloads,
	// and sends it.
	registry *registry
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
	}
	s.registry = newRegistry(s.log, cfg.CheckStore, s.upsert, s.deleteRegistration)
	go s.registry.run(s.shutDownCh)
	return s
}

// RegisterWorkload registers the services of workload. It returns an error if
// a registration cannot be made or the servers refuse it. When the servers do
// not answer there is none: the registrations are sent until they have them.
func (s *ServiceRegistrationHandler) RegisterWorkload(workload *serviceregistration.WorkloadServices) error {
	wanted, err := s.startWorkload(workload)
	if err != nil {
		return err
	}
	return s.registry.update(wanted, nil)
}

// startWorkload returns the registrations of workload, and starts the watch of
// its checks.
func (s *ServiceRegistrationHandler) startWorkload(workload *serviceregistration.WorkloadServices) ([]wantedService, error) {
	// Check whether we are enabled or not first. Hitting this likely means
	// there is a bug within the implicit constraint, or process using it, as
	// that should guard ever placing an allocation on this client.
	if !s.registrationEnabled {
		return nil, errors.New(`service registration provider "nomad" not enabled`)
	}

	// Collect all errors generating service registrations.
	var mErr multierror.Error

	wanted := make([]wantedService, 0, len(workload.Services))

	// Iterate over the services and generate a hydrated registration object for
	// each. All services are part of a single allocation, therefore we cannot
	// have one failure without all becoming a failure.
	for _, serviceSpec := range workload.Services {
		serviceRegistration, err := s.generateNomadServiceRegistration(serviceSpec, workload)
		if err != nil {
			mErr.Errors = append(mErr.Errors, err)
			continue
		}
		service := wantedService{reg: serviceRegistration}
		if s.cfg.CheckStore != nil {
			service.health = newReadyEntry(workload, serviceSpec)
		}
		wanted = append(wanted, service)
	}

	// If we generated any errors, return this to the caller.
	if err := mErr.ErrorOrNil(); err != nil {
		return nil, err
	}

	// Service registrations look ok; startup check watchers as specified. The
	// astute observer may notice the services are not actually registered yet -
	// this is the same as the Consul flow so hopefully things just work out.
	serviceregistration.ForEachCheck(workload.Services, func(service *structs.Service, check *structs.ServiceCheck) {
		if check.TriggersRestarts() {
			s.checkWatcher.Watch(workload.AllocInfo.AllocID, workload.Name(), watchID(workload, service, check), check, workload.Restarter)
		}
	})

	return wanted, nil
}

// Reassert sends the registrations of the running workloads to the servers
// again. The servers delete the registrations of a node they mark down; the
// client calls this when its heartbeat brings the node back, so the services
// of its running allocations are found again. It does not wait for the servers.
func (s *ServiceRegistrationHandler) Reassert() { s.registry.resend() }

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
	s.unwatch(workload, nil)

	// The registry logs what the servers refuse, and the caller has nothing
	// else to do about it.
	_ = s.registry.update(nil, removedServices(workload))
}

// watchID returns the ID under which the check watcher follows check.
func watchID(workload *serviceregistration.WorkloadServices, service *structs.Service, check *structs.ServiceCheck) string {
	return string(structs.NomadCheckID(workload.AllocInfo.AllocID, workload.AllocInfo.Group, service, check))
}

// unwatch ends the watch of the checks of workload, but not of those that
// updated has under the same ID with a check_restart block. updated is nil
// when the workload ends.
func (s *ServiceRegistrationHandler) unwatch(workload, updated *serviceregistration.WorkloadServices) {
	watched := make(map[string]struct{})
	if updated != nil {
		serviceregistration.ForEachCheck(updated.Services, func(service *structs.Service, check *structs.ServiceCheck) {
			if check.TriggersRestarts() {
				watched[watchID(updated, service, check)] = struct{}{}
			}
		})
	}
	serviceregistration.ForEachCheck(workload.Services, func(service *structs.Service, check *structs.ServiceCheck) {
		id := watchID(workload, service, check)
		if _, ok := watched[id]; !ok {
			s.checkWatcher.Unwatch(id)
		}
	})
}

// removedServices returns the registrations of workload to remove.
func removedServices(workload *serviceregistration.WorkloadServices) []droppedService {
	dropped := make([]droppedService, len(workload.Services))
	for i, service := range workload.Services {
		dropped[i] = droppedService{
			namespace: workload.ProviderNamespace,
			id:        serviceregistration.MakeAllocServiceID(workload.AllocInfo.AllocID, workload.Name(), service),
		}
	}
	return dropped
}

// deleteRegistration deletes a registration on the servers.
func (s *ServiceRegistrationHandler) deleteRegistration(namespace, id string) error {
	args := structs.ServiceRegistrationDeleteByIDRequest{
		ID: id,
		WriteRequest: structs.WriteRequest{
			Region:    s.cfg.Region,
			Namespace: namespace,
			AuthToken: s.cfg.NodeSecret,
		},
	}
	var resp structs.ServiceRegistrationDeleteByIDResponse
	err := s.cfg.RPCFn(structs.ServiceRegistrationDeleteByIDRPCMethod, &args, &resp)

	// The API lets an operator delete orphaned registrations. One of a running
	// service may be deleted by accident, or an earlier request may have
	// reached the servers though its answer was lost: it is gone as wanted.
	if err != nil && strings.Contains(err.Error(), "service registration not found") {
		s.log.Info("attempted to delete non-existent service registration", "service_id", id, "namespace", namespace)
		return nil
	}
	return err
}

func (s *ServiceRegistrationHandler) UpdateWorkload(old, new *serviceregistration.WorkloadServices) error {

	removed, new := s.dedupUpdatedWorkload(old, new)

	// Without the registrations of the new services nothing changes.
	var wanted []wantedService
	if len(new.Services) > 0 {
		var err error
		if wanted, err = s.startWorkload(new); err != nil {
			return err
		}
	}

	// Also of the services that stay: a check may have another ID now, or no
	// check_restart block any more.
	s.unwatch(old, new)

	return s.registry.update(wanted, removedServices(removed))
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

// Shutdown ends the loop that sends to the servers. It does not wait for a
// request that is on its way.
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
