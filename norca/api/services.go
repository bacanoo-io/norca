// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"
)

// ServiceRegistration is an instance of a single allocation advertising itself
// as a named service with a specific address. Each registration is constructed
// from the job specification Service block. Whether the service is registered
// within Nomad, and therefore generates a ServiceRegistration is controlled by
// the Service.Provider parameter.
type ServiceRegistration struct {

	// ID is the unique identifier for this registration. It currently follows
	// the Consul service registration format to provide consistency between
	// the two solutions.
	ID string

	// ServiceName is the human friendly identifier for this service
	// registration.
	ServiceName string

	// Namespace represents the namespace within which this service is
	// registered.
	Namespace string

	// NodeID is Node.ID on which this service registration is currently
	// running.
	NodeID string

	// Datacenter is the DC identifier of the node as identified by
	// Node.Datacenter.
	Datacenter string

	// JobID is Job.ID and represents the job which contained the service block
	// which resulted in this service registration.
	JobID string

	// AllocID is Allocation.ID and represents the allocation within which this
	// service is running.
	AllocID string

	// Tags are determined from either Service.Tags or Service.CanaryTags and
	// help identify this service. Tags can also be used to perform lookups of
	// services depending on their state and role.
	Tags []string

	// Address is the IP address of this service registration. This information
	// comes from the client and is not guaranteed to be routable; this depends
	// on cluster network topology.
	Address string

	// Port is the port number on which this service registration is bound. It
	// is determined by a combination of factors on the client.
	Port int

	// Ready reports whether the service instance can receive traffic, as
	// determined by the startup and readiness checks of the service. Services
	// without such checks are always ready. Registrations written by clients
	// that predate check roles report false.
	Ready bool

	// Health is the aggregate state (passing, warning or critical) of the
	// startup, readiness and role-less checks of the instance. It is empty
	// for registrations written before the health-based catalog.
	Health string

	// Checks are the states of the checks of the instance.
	Checks []*ServiceRegistrationCheck

	// HealthUpdatedAt is the time (Unix nanoseconds) at which the servers
	// last recorded a change of the health of the instance.
	HealthUpdatedAt int64

	// Meta is the meta of the service.
	Meta map[string]string

	// Discovery holds the discovery settings of the service.
	Discovery *ServiceDiscovery

	// External is set for external services, which are not tied to an
	// allocation.
	External *ServiceExternal

	CreateIndex uint64
	ModifyIndex uint64
}

// The health states of service registrations and their checks.
const (
	ServiceHealthPassing  = "passing"
	ServiceHealthWarning  = "warning"
	ServiceHealthCritical = "critical"
)

// ServiceRegistrationCheck is the state of one check of a service instance.
type ServiceRegistrationCheck struct {
	ID     string // checks of external services only
	Name   string
	Role   string
	Status string
	Output string
}

// ErrDiscoveryFailover refuses a discovery block that names failover
// regions: service discovery answers with the instances of its own region
// only.
var ErrDiscoveryFailover = errors.New("discovery failover is not supported: service discovery is region-local")

// ServiceDiscovery is the discovery block of a service using the Nomad
// provider: the topology preference within the region and whether instances
// that are not ready are discoverable.
type ServiceDiscovery struct {
	// Prefer is "none" (default), "datacenter" or "region".
	Prefer string `mapstructure:"prefer" hcl:"prefer,optional"`

	// MinLocal is the number of instances a topology tier must hold before
	// the next tier is left out.
	MinLocal int `mapstructure:"min_local" hcl:"min_local,optional"`

	// OverflowFraction is the fraction of all instances a topology tier must
	// hold before the next tier is left out; 0 disables the rule. When it is
	// nil, the servers of the region fill in their default at registration
	// (the default_overflow_fraction server setting, 0.2 unless configured).
	OverflowFraction *float64 `mapstructure:"overflow_fraction" hcl:"overflow_fraction,optional"`

	// IncludeNotReady makes instances that are not ready discoverable too.
	IncludeNotReady bool `mapstructure:"include_not_ready" hcl:"include_not_ready,optional"`
}

// UnmarshalJSON decodes a discovery block and refuses one with failover
// regions (ErrDiscoveryFailover) instead of dropping them.
func (d *ServiceDiscovery) UnmarshalJSON(data []byte) error {
	if err := refuseJSONFields(data, map[string]error{"failover": ErrDiscoveryFailover}); err != nil {
		return err
	}
	type plain ServiceDiscovery
	return json.Unmarshal(data, (*plain)(d))
}

// refuseJSONFields returns the error of a field of the JSON object data that
// refused names, by its lower case name: field names match without regard to
// case, as encoding/json matches them.
func refuseJSONFields(data []byte, refused map[string]error) error {
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil {
		// Not an object: the decoding that follows reports it.
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		if err, ok := refused[strings.ToLower(name)]; ok {
			return err
		}
	}
	return nil
}

// DefaultServiceDiscoveryOverflowFraction is the default of the
// default_overflow_fraction server setting. Canonicalize does not fill it in:
// an unset OverflowFraction is sent as such and resolved by the servers.
const DefaultServiceDiscoveryOverflowFraction = 0.2

// Canonicalize sets the defaults of the discovery block. A nil
// OverflowFraction stays nil, so the servers apply their configured default.
func (d *ServiceDiscovery) Canonicalize() {
	if d == nil {
		return
	}
	if d.Prefer == "" {
		d.Prefer = "none"
	}
}

// ServiceRegistrationListStub represents all service registrations held within a
// single namespace.
type ServiceRegistrationListStub struct {

	// Namespace details the namespace in which these services have been
	// registered.
	Namespace string

	// Services is a list of services found within the namespace.
	Services []*ServiceRegistrationStub
}

// ServiceRegistrationStub is the stub object describing an individual
// namespaced service. The object is built in a manner which would allow us to
// add additional fields in the future, if we wanted.
type ServiceRegistrationStub struct {

	// ServiceName is the human friendly name for this service as specified
	// within Service.Name.
	ServiceName string

	// Tags is a list of unique tags found for this service. The list is
	// de-duplicated automatically by Nomad.
	Tags []string
}

// Services is used to query the service endpoints.
type Services struct {
	client *Client
}

// Services returns a new handle on the services endpoints.
func (c *Client) Services() *Services {
	return &Services{client: c}
}

// List can be used to list all service registrations currently stored within
// the target namespace. It returns a stub response object.
func (s *Services) List(q *QueryOptions) ([]*ServiceRegistrationListStub, *QueryMeta, error) {
	var resp []*ServiceRegistrationListStub
	qm, err := s.client.query("/v1/services", &resp, q)
	if err != nil {
		return nil, qm, err
	}
	return resp, qm, nil
}

// Get is used to return a list of service registrations whose name matches the
// specified parameter.
func (s *Services) Get(serviceName string, q *QueryOptions) ([]*ServiceRegistration, *QueryMeta, error) {
	var resp []*ServiceRegistration
	qm, err := s.client.query("/v1/service/"+url.PathEscape(serviceName), &resp, q)
	if err != nil {
		return nil, qm, err
	}
	return resp, qm, nil
}

// Delete can be used to delete an individual service registration as defined
// by its service name and service ID.
func (s *Services) Delete(serviceName, serviceID string, q *WriteOptions) (*WriteMeta, error) {
	path := fmt.Sprintf("/v1/service/%s/%s", url.PathEscape(serviceName), url.PathEscape(serviceID))
	wm, err := s.client.delete(path, nil, nil, q)
	if err != nil {
		return nil, err
	}
	return wm, nil
}

// CheckRestart describes if and when a task should be restarted based on
// failing health checks.
type CheckRestart struct {
	Limit          int            `mapstructure:"limit" hcl:"limit,optional"`
	Grace          *time.Duration `mapstructure:"grace" hcl:"grace,optional"`
	IgnoreWarnings bool           `mapstructure:"ignore_warnings" hcl:"ignore_warnings,optional"`
}

// Canonicalize CheckRestart fields if not nil.
func (c *CheckRestart) Canonicalize() {
	if c == nil {
		return
	}

	if c.Grace == nil {
		c.Grace = pointerOf(1 * time.Second)
	}
}

// Copy returns a copy of CheckRestart or nil if unset.
func (c *CheckRestart) Copy() *CheckRestart {
	if c == nil {
		return nil
	}

	nc := new(CheckRestart)
	nc.Limit = c.Limit
	if c.Grace != nil {
		g := *c.Grace
		nc.Grace = &g
	}
	nc.IgnoreWarnings = c.IgnoreWarnings
	return nc
}

// Merge values from other CheckRestart over default values on this
// CheckRestart and return merged copy.
func (c *CheckRestart) Merge(o *CheckRestart) *CheckRestart {
	if c == nil {
		// Just return other
		return o
	}

	nc := c.Copy()

	if o == nil {
		// Nothing to merge
		return nc
	}

	if o.Limit > 0 {
		nc.Limit = o.Limit
	}

	if o.Grace != nil {
		nc.Grace = o.Grace
	}

	if o.IgnoreWarnings {
		nc.IgnoreWarnings = o.IgnoreWarnings
	}

	return nc
}

// ServiceCheck represents a Nomad job-submitters view of a Consul service health check.
type ServiceCheck struct {
	Name                   string              `hcl:"name,optional"`
	Type                   string              `hcl:"type,optional"`
	Command                string              `hcl:"command,optional"`
	Args                   []string            `hcl:"args,optional"`
	Path                   string              `hcl:"path,optional"`
	Protocol               string              `hcl:"protocol,optional"`
	PortLabel              string              `mapstructure:"port" hcl:"port,optional"`
	Expose                 bool                `hcl:"expose,optional"`
	AddressMode            string              `mapstructure:"address_mode" hcl:"address_mode,optional"`
	Advertise              string              `hcl:"advertise,optional"` // not used: the servers do not take it over
	Interval               time.Duration       `hcl:"interval,optional"`
	Timeout                time.Duration       `hcl:"timeout,optional"`
	InitialStatus          string              `mapstructure:"initial_status" hcl:"initial_status,optional"`
	TLSServerName          string              `mapstructure:"tls_server_name" hcl:"tls_server_name,optional"`
	TLSSkipVerify          bool                `mapstructure:"tls_skip_verify" hcl:"tls_skip_verify,optional"`
	Header                 map[string][]string `hcl:"header,block"`
	Method                 string              `hcl:"method,optional"`
	CheckRestart           *CheckRestart       `mapstructure:"check_restart" hcl:"check_restart,block"`
	GRPCService            string              `mapstructure:"grpc_service" hcl:"grpc_service,optional"`
	GRPCUseTLS             bool                `mapstructure:"grpc_use_tls" hcl:"grpc_use_tls,optional"`
	TaskName               string              `mapstructure:"task" hcl:"task,optional"`
	SuccessBeforePassing   int                 `mapstructure:"success_before_passing" hcl:"success_before_passing,optional"`
	FailuresBeforeCritical int                 `mapstructure:"failures_before_critical" hcl:"failures_before_critical,optional"`
	Body                   string              `hcl:"body,optional"`
	OnUpdate               string              `mapstructure:"on_update" hcl:"on_update,optional"`
	Role                   string              `hcl:"role,optional"`
	StartupTimeout         time.Duration       `mapstructure:"startup_timeout" hcl:"startup_timeout,optional"`
}

const (
	// CheckRoleStartup marks the check that tells whether the task has
	// finished starting. It gates the other checks of the task and restarts
	// the task if it does not pass within StartupTimeout.
	CheckRoleStartup = "startup"

	// CheckRoleReadiness marks a check that tells whether the service instance
	// can receive traffic. It never restarts the task.
	CheckRoleReadiness = "readiness"

	// CheckRoleLiveness marks a check whose failure restarts the task. It does
	// not affect the health of the service.
	CheckRoleLiveness = "liveness"
)

// Service represents a Nomad job-submitters view of a Consul or Nomad service.
type Service struct {
	Name              string            `hcl:"name,optional"`
	Tags              []string          `hcl:"tags,optional"`
	CanaryTags        []string          `mapstructure:"canary_tags" hcl:"canary_tags,optional"`
	EnableTagOverride bool              `mapstructure:"enable_tag_override" hcl:"enable_tag_override,optional"`
	PortLabel         string            `mapstructure:"port" hcl:"port,optional"`
	AddressMode       string            `mapstructure:"address_mode" hcl:"address_mode,optional"`
	Address           string            `hcl:"address,optional"`
	AddressFamily     string            `mapstructure:"address_family" hcl:"address_family,optional"`
	Checks            []ServiceCheck    `hcl:"check,block"`
	CheckRestart      *CheckRestart     `mapstructure:"check_restart" hcl:"check_restart,block"`
	Connect           *ConsulConnect    `hcl:"connect,block"`
	Meta              map[string]string `hcl:"meta,block"`
	CanaryMeta        map[string]string `hcl:"canary_meta,block"`
	TaggedAddresses   map[string]string `hcl:"tagged_addresses,block"`
	TaskName          string            `mapstructure:"task" hcl:"task,optional"`
	OnUpdate          string            `mapstructure:"on_update" hcl:"on_update,optional"`

	// Provider defines which backend system provides the service registration,
	// either "consul" (default) or "nomad".
	Provider string `hcl:"provider,optional"`

	// Discovery holds the discovery settings of a service using the Nomad
	// provider.
	Discovery *ServiceDiscovery `hcl:"discovery,block"`

	// MTLS is the native mTLS configuration of a service using the Nomad
	// provider.
	MTLS *ServiceMTLS `hcl:"mtls,block"`

	// Expose declares how the service is made reachable from outside the
	// cluster. The servers turn a load_balancer block into the
	// norca_lb_* service meta keys, which a load balancer operator (an
	// external application) reads.
	Expose *ServiceExpose `hcl:"expose,block"`
}

// ServiceExpose is the expose block of a service.
type ServiceExpose struct {
	LoadBalancer *ServiceLoadBalancer `mapstructure:"load_balancer" hcl:"load_balancer,block"`
}

// ServiceLoadBalancer asks a load balancer operator for a load balancer in
// front of the service. The load balancer itself is created by the operator
// that handles the class, not by Norca.
type ServiceLoadBalancer struct {
	// Class names the provider the operator uses, e.g. "nomad" for the
	// self-hosted proxy or the class of a cloud operator.
	Class string `mapstructure:"class" hcl:"class"`

	// Port is the port of the load balancer.
	Port int `mapstructure:"port" hcl:"port"`

	// Internal asks for a load balancer that is not reachable from the
	// internet.
	Internal bool `mapstructure:"internal" hcl:"internal,optional"`
}

// Service meta keys the load_balancer block is written to. A load balancer
// operator may also read them from services marked by hand.
const (
	ServiceMetaLBClass    = "norca_lb_class"
	ServiceMetaLBPort     = "norca_lb_port"
	ServiceMetaLBInternal = "norca_lb_internal"
)

const (
	OnUpdateRequireHealthy = "require_healthy"
	OnUpdateIgnoreWarn     = "ignore_warnings"
	OnUpdateIgnore         = "ignore"

	// ServiceProviderConsul registers services in Consul. It is the default
	// only for services with a Connect block, which needs Consul.
	ServiceProviderConsul = "consul"

	// ServiceProviderNomad is the native service discovery provider and the
	// default for services without a Connect block.
	ServiceProviderNomad = "nomad"
)

// Canonicalize the Service by ensuring its name and address mode are set. Task
// will be nil for group services.
func (s *Service) Canonicalize(t *Task, tg *TaskGroup, job *Job) {
	if s.Name == "" {
		if t != nil {
			s.Name = fmt.Sprintf("%s-%s-%s", *job.Name, *tg.Name, t.Name)
		} else {
			s.Name = fmt.Sprintf("%s-%s", *job.Name, *tg.Name)
		}
	}

	// Default to AddressModeAuto
	if s.AddressMode == "" {
		s.AddressMode = "auto"
	}

	s.Discovery.Canonicalize()
	s.MTLS.Canonicalize()

	// Default to OnUpdateRequireHealthy
	if s.OnUpdate == "" {
		s.OnUpdate = OnUpdateRequireHealthy
	}

	// Default the service provider: the native catalog, unless the service
	// uses Connect, which needs Consul.
	if s.Provider == "" {
		s.Provider = ServiceProviderNomad
		if s.Connect != nil {
			s.Provider = ServiceProviderConsul
		}
	}

	if len(s.Meta) == 0 {
		s.Meta = nil
	}

	if len(s.CanaryMeta) == 0 {
		s.CanaryMeta = nil
	}

	if len(s.TaggedAddresses) == 0 {
		s.TaggedAddresses = nil
	}

	s.Connect.Canonicalize()

	// Canonicalize CheckRestart on Checks and merge Service.CheckRestart
	// into each check.
	for i, check := range s.Checks {
		// Startup and readiness checks never use check_restart, so they do
		// not inherit it from the service.
		if check.Role != CheckRoleStartup && check.Role != CheckRoleReadiness {
			s.Checks[i].CheckRestart = s.CheckRestart.Merge(check.CheckRestart)
		}
		s.Checks[i].CheckRestart.Canonicalize()

		if s.Checks[i].SuccessBeforePassing < 0 {
			s.Checks[i].SuccessBeforePassing = 0
		}

		if s.Checks[i].FailuresBeforeCritical < 0 {
			s.Checks[i].FailuresBeforeCritical = 0
		}

		// Inhert Service
		if s.Checks[i].OnUpdate == "" {
			s.Checks[i].OnUpdate = s.OnUpdate
		}
	}
}
