// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// ServiceInspector reads the services of jobs from their specification and
// the owners of a service name from the catalog and the releases of Norca
// (host.ServiceInspector).
//
// It caches what it reads from the cluster, the jobs of the releases of a
// namespace and the owners of a name, for its own lifetime: make one for each
// plan run (NewServiceInspector), as the cluster may change between runs.
type ServiceInspector struct {
	source ServiceSource

	mu     sync.Mutex
	jobs   map[string]map[string]host.ReleaseRef // namespace -> job ID -> release
	owners map[[2]string][]host.ServiceOwner     // namespace, name -> owners
}

var _ host.ServiceInspector = (*ServiceInspector)(nil)

// ServiceSource is what a ServiceInspector reads from a cluster: the HTTP API
// of Norca (NewServiceInspector) or, in a server, its own endpoints. An error
// that means "not found" wraps host.ErrNotFound.
type ServiceSource interface {
	// ServiceJobIDs returns the job IDs of the registrations of the service
	// name in namespace, in any order and with repeats.
	ServiceJobIDs(ctx context.Context, namespace, name string) ([]string, error)
	// Releases returns the releases of namespace.
	Releases(ctx context.Context, namespace string) ([]*api.Release, error)
	// Revision returns revision n of the release name of namespace.
	Revision(ctx context.Context, namespace, name string, n uint64) (*api.ReleaseRevision, error)
}

// NewServiceInspector returns an inspector over the cluster of client.
func NewServiceInspector(client *api.Client) *ServiceInspector {
	return NewServiceInspectorFrom(apiServiceSource{client: client})
}

// NewServiceInspectorFrom returns an inspector that reads the cluster through
// source.
func NewServiceInspectorFrom(source ServiceSource) *ServiceInspector {
	return &ServiceInspector{source: source}
}

// apiServiceSource is a ServiceSource over the HTTP API.
type apiServiceSource struct {
	client *api.Client
}

func (s apiServiceSource) ServiceJobIDs(ctx context.Context, namespace, name string) ([]string, error) {
	regs, _, err := s.client.Services().Get(name, query(ctx, namespace))
	if err != nil {
		return nil, notFound(err)
	}

	ids := make([]string, 0, len(regs))

	for _, reg := range regs {
		if reg != nil {
			ids = append(ids, reg.JobID)
		}
	}

	return ids, nil
}

func (s apiServiceSource) Releases(ctx context.Context, namespace string) ([]*api.Release, error) {
	rels, _, err := s.client.Releases().List(query(ctx, namespace))

	return rels, notFound(err)
}

func (s apiServiceSource) Revision(ctx context.Context, namespace, name string, n uint64) (*api.ReleaseRevision, error) {
	rev, _, err := s.client.Releases().Revision(name, n, query(ctx, namespace))

	return rev, notFound(err)
}

// JobServices decodes the job as the release API takes it and returns its
// services and lookups (JobServicesOf).
func (*ServiceInspector) JobServices(_ context.Context, job host.Job) (host.JobServices, error) {
	return JobServicesOf(job)
}

// JobServicesOf decodes the job as the release API takes it and returns its
// services and lookups. The provider of a service is the one the API
// defaults: the built-in catalog, Consul for a service that uses Connect. It
// reads nothing from a cluster.
func JobServicesOf(job host.Job) (host.JobServices, error) {
	var spec api.Job
	if err := json.Unmarshal(job.Spec, &spec); err != nil {
		return host.JobServices{}, fmt.Errorf("job %s: %w", job.ID, err)
	}

	out := host.JobServices{Namespace: job.Namespace, Datacenters: slices.Clone(spec.Datacenters)}
	if out.Namespace == "" && spec.Namespace != nil {
		out.Namespace = *spec.Namespace
	}

	for _, g := range spec.TaskGroups {
		if g == nil {
			continue
		}

		gs := host.GroupServices{Name: deref(g.Name)}
		for _, s := range g.Services {
			gs.Services = append(gs.Services, serviceDecl(s, false))
		}

		for _, t := range g.Tasks {
			if t == nil {
				continue
			}

			for _, s := range t.Services {
				gs.Services = append(gs.Services, serviceDecl(s, true))
			}

			for _, l := range t.ServiceLookups {
				if l == nil {
					continue
				}

				out.Lookups = append(out.Lookups, host.LookupDecl{
					Task: t.Name, Service: l.Service, Namespace: l.Namespace, Datacenters: slices.Clone(l.Datacenters),
				})
			}
		}

		out.Groups = append(out.Groups, gs)
	}

	return out, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}

	return *s
}

func serviceDecl(s *api.Service, taskLevel bool) host.ServiceDecl {
	if s == nil {
		return host.ServiceDecl{TaskLevel: taskLevel}
	}

	provider := s.Provider
	if provider == "" {
		provider = api.ServiceProviderNomad
		if s.Connect != nil {
			provider = api.ServiceProviderConsul
		}
	}

	return host.ServiceDecl{Name: s.Name, Provider: provider, TaskLevel: taskLevel, HasChecks: len(s.Checks) > 0}
}

// ServiceOwners returns the jobs that register name in namespace, sorted by
// job ID, each with the release of the namespace whose current revision holds
// a job of that ID (nil for a job of no release). A name the catalog does not
// know has no owners. A refusal of the token (403) on the release list fails
// the whole lookup: degrading would report "no release" for a job that has
// one.
func (i *ServiceInspector) ServiceOwners(ctx context.Context, namespace, name string) ([]host.ServiceOwner, error) {
	key := [2]string{namespace, name}

	i.mu.Lock()
	cached, ok := i.owners[key]
	i.mu.Unlock()

	if ok {
		return slices.Clone(cached), nil
	}

	ids, err := i.source.ServiceJobIDs(ctx, namespace, name)
	if err != nil {
		if errors.Is(err, host.ErrNotFound) {
			return nil, nil
		}

		return nil, err
	}

	slices.Sort(ids)
	ids = slices.Compact(ids)

	// A name no job registers needs no release list: the common case of a
	// new service in a plan check costs one catalog read.
	var jobs map[string]host.ReleaseRef

	if len(ids) > 0 {
		if jobs, err = i.releaseJobs(ctx, namespace); err != nil {
			return nil, err
		}
	}

	owners := make([]host.ServiceOwner, 0, len(ids))

	for _, id := range ids {
		o := host.ServiceOwner{JobID: id}
		if ref, ok := jobs[id]; ok {
			o.Release = &ref
		}

		owners = append(owners, o)
	}

	i.mu.Lock()
	if i.owners == nil {
		i.owners = map[[2]string][]host.ServiceOwner{}
	}

	i.owners[key] = owners
	i.mu.Unlock()

	return slices.Clone(owners), nil
}

// addReleaseJobs adds the job IDs of the current revision of rel, read in
// namespace, to jobs, each with rel. A release without a revision, or whose revision is gone,
// holds none.
func (i *ServiceInspector) addReleaseJobs(
	ctx context.Context, namespace string, rel *api.Release, jobs map[string]host.ReleaseRef,
) error {
	if rel == nil || rel.Spec == nil || rel.Spec.Revision == 0 {
		return nil
	}

	rev, err := i.source.Revision(ctx, namespace, rel.Name, rel.Spec.Revision)
	if errors.Is(err, host.ErrNotFound) {
		return nil
	}

	if err != nil {
		return err
	}

	if rev == nil {
		return nil
	}

	for _, r := range rev.Resources {
		if r != nil && r.Type == string(resource.KindJob) && r.Job != nil && r.Job.ID != nil {
			jobs[*r.Job.ID] = host.ReleaseRef{Namespace: rel.Namespace, Name: rel.Name}
		}
	}

	return nil
}

// releaseJobs returns the release of each job ID held by the current
// revisions of the releases of namespace.
func (i *ServiceInspector) releaseJobs(ctx context.Context, namespace string) (map[string]host.ReleaseRef, error) {
	i.mu.Lock()
	cached, ok := i.jobs[namespace]
	i.mu.Unlock()

	if ok {
		return cached, nil
	}

	rels, err := i.source.Releases(ctx, namespace)
	if err != nil && !errors.Is(err, host.ErrNotFound) {
		return nil, err
	}

	jobs := map[string]host.ReleaseRef{}

	for _, rel := range rels {
		if err := i.addReleaseJobs(ctx, namespace, rel, jobs); err != nil {
			return nil, err
		}
	}

	i.mu.Lock()
	if i.jobs == nil {
		i.jobs = map[string]map[string]host.ReleaseRef{}
	}

	i.jobs[namespace] = jobs
	i.mu.Unlock()

	return jobs, nil
}
