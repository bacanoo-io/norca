// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package host

import "context"

// JobServices are the services and the service lookups a job declares, as
// the host reads them from the job's specification. The engine never looks
// into a job spec itself; a plan check that needs them asks the host.
type JobServices struct {
	// Namespace is the namespace of the job as written; empty means the
	// namespace of the release.
	Namespace string
	// Datacenters are the datacenters of the job.
	Datacenters []string
	// Groups are the services of the task groups, those of their tasks
	// included, in the order of the job.
	Groups []GroupServices
	// Lookups are the service lookups of the tasks of the job.
	Lookups []LookupDecl
}

// GroupServices are the services of one task group.
type GroupServices struct {
	// Name is the name of the group.
	Name string
	// Services are the services of the group and of its tasks.
	Services []ServiceDecl
}

// ServiceDecl is one service block of a job.
type ServiceDecl struct {
	// Name is the name in the catalog.
	Name string
	// Provider is the provider that registers the service, with the
	// default of the host applied ("nomad" for the built-in catalog).
	Provider string
	// TaskLevel is true when a task declares the service, false for a
	// group.
	TaskLevel bool
	// HasChecks is true when the service has at least one check.
	HasChecks bool
}

// LookupDecl is one service lookup of a task.
type LookupDecl struct {
	// Task is the name of the task that looks the service up.
	Task string
	// Service is the name of the service looked up.
	Service string
	// Namespace is the namespace of the service as written; empty means
	// the namespace of the job.
	Namespace string
	// Datacenters limit the instances; empty means all of the region.
	Datacenters []string
}

// ServiceOwner is a job that registers a service name in the catalog.
type ServiceOwner struct {
	// JobID is the ID of the job.
	JobID string
	// Release is the release that owns the job; nil for a job of no
	// release.
	Release *ReleaseRef
}

// ServiceInspector reports the services a job declares and who registers a
// name in the catalog. It is optional: an engine without it (WithServiceInspector)
// skips the plan checks that need it. An inspector lives for one plan run, so
// it may cache what it reads from the cluster.
type ServiceInspector interface {
	// JobServices returns the services and the lookups declared by job.
	JobServices(ctx context.Context, job Job) (JobServices, error)
	// ServiceOwners returns the jobs of namespace that register the service
	// name, sorted by job ID. A name no job registers has no owners and no
	// error.
	ServiceOwners(ctx context.Context, namespace, name string) ([]ServiceOwner, error)
}
