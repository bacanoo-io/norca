// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package host

import (
	"context"
	"time"

	"github.com/bacanoo-io/norca/rigger/module"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// ReleaseRef names a release. Releases live in a namespace.
type ReleaseRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ModuleRef identifies the module version a revision was made from.
type ModuleRef struct {
	// Name is the name of the module (its module block).
	Name string `json:"name"`
	// Source is the address of the module, for example "norca/nats".
	Source string `json:"source"`
	// Version is the exact version.
	Version string `json:"version"`
	// Ref is the tag the version was found by; empty for a local module.
	Ref string `json:"ref,omitempty"`
	// Commit is the git commit the module was fetched at. For a module of
	// a stack's own directory it is the commit of the stack, when the stack
	// has one (Stack.SetCommit, a published stack); for one of a part's own
	// directory, the commit of the part. It is recorded, and no part of the
	// digest of the release.
	Commit string `json:"commit,omitempty"`
	// Digest is the tree digest of the module version (design 8.1).
	Digest string `json:"digest"`
	// Signers are the key IDs of the signatures that verified the digest.
	Signers []string `json:"signers,omitempty"`
	// Requires are the requirements of the module on the cluster, which
	// the server checks.
	Requires *module.Requires `json:"requires,omitempty"`
	// Signatures are the signatures of the digest, which the admission of
	// the server verifies against its trusted keys (design 8.2).
	Signatures []Signature `json:"signatures,omitempty"`
}

// Signature is a signed statement about a tree digest (design 8.1): a
// cosign simple signing payload and its signature.
type Signature struct {
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}

// Revision is a revision of a release, as the engine needs it.
type Revision struct {
	Release ReleaseRef `json:"release"`
	// Number is the number of the revision, counted by the server.
	Number uint64 `json:"number"`
	// Module is the module version the revision was made from.
	Module ModuleRef `json:"module"`
	// Digest covers the module digest, the values and the settings that
	// change the release (not Wait and Timeout) the revision was applied
	// with. The engine compares it with its own to decide that a release is
	// unchanged (design 9.2, 9.3).
	Digest string `json:"digest"`
	// Owner is the stack that installed the release (StackOwner); empty
	// for a release installed on its own.
	Owner string `json:"owner,omitempty"`
	// ForeignManager is the package manager that applied the revision when
	// that is not this one; a take-over of it is asked for (Adopt).
	ForeignManager string `json:"foreign_manager,omitempty"`
	// Status is the status of the revision as the server reports it. Of a
	// current revision it is StatusDeployed only when its release is too.
	Status string `json:"status"`
	// CreatedAt is when the server made the revision.
	CreatedAt time.Time `json:"created_at"`
	// Warnings are what the server said of the apply that made the
	// revision, for the user; none for a revision that was read.
	Warnings []string `json:"warnings,omitempty"`
	// Gate is the state of the approval gates of jobs that the operation
	// of the revision ended at, as the server reports it in the Ready
	// condition of the release: the deployments that wait for an
	// operator's approval, or that were rejected or failed after it.
	// Empty when no gate held the operation, and once its deployments
	// succeeded.
	Gate string `json:"gate,omitempty"`
	// Held are the resources the release keeps held, as the status of a
	// current revision says (Change.Held): "<kind>/<namespace>/<name>:
	// <reason>", "<kind>/<name>: <reason>" for a kind of the whole cluster.
	// None for a revision that was not read as the current one.
	Held []string `json:"held,omitempty"`
}

// StatusDeployed is the status of a revision that was applied
// successfully. A current revision of any other is applied again, also by
// the same content.
const StatusDeployed = "deployed"

// StackOwner is a stack as the owner of releases: "<namespace>/<name>".
// Two namespaces may each have a stack of one name.
func StackOwner(namespace, name string) string {
	return namespace + "/" + name
}

// Settings are the settings of a release that a stack may set (design 6.4).
type Settings struct {
	// Atomic restores the previous revision when an apply fails; nil lets
	// the namespace decide.
	Atomic *bool `json:"atomic,omitempty"`
	// Wait waits until the deployments of the jobs are healthy.
	Wait bool `json:"wait"`
	// Timeout bounds the wait; zero leaves it to the server.
	Timeout time.Duration `json:"timeout,omitempty"`
	// MaxHistory is the number of revisions the server keeps; zero leaves
	// it to the server.
	MaxHistory int `json:"max_history,omitempty"`
}

// ApplyRequest is what the engine asks the release API to plan or apply.
type ApplyRequest struct {
	Release ReleaseRef `json:"release"`
	Module  ModuleRef  `json:"module"`
	// Digest is recorded in the revision; see Revision.Digest.
	Digest string `json:"digest"`
	// Owner is the stack (StackOwner); see Revision.Owner.
	Owner string `json:"owner,omitempty"`
	// Values are the values of the variables of the module, without the
	// sensitive ones: they are recorded in the revision (design 6.3).
	Values map[string]any `json:"values,omitempty"`
	// Resources are the evaluated resources of the release.
	Resources []resource.Resource `json:"resources"`
	// Secrets are the secret items of the Variable resources and the
	// client secrets of the auth methods, by the kind and name of the
	// resource (SecretsKey): never recorded in a revision (design 6.3).
	Secrets  map[string]map[string]Sensitive `json:"-"`
	Settings Settings                        `json:"settings"`
	// Adopt takes over a release whose newest revision another package
	// manager applied (the pack manager) or another stack owns; without it
	// the server refuses the apply. It is a choice of one run, not part of
	// what is applied, so it is not in the digest. A plan asks with it, to
	// show what a take-over would change.
	Adopt bool `json:"-"`
	// TakeOwnership takes over the resources of the release that another
	// release owns (Change.Owner); without it the server refuses the apply.
	// As Adopt, a choice of one run that a plan asks with.
	TakeOwnership bool `json:"-"`
	// Federation applies the release as part of the configuration package
	// of a federation: the server takes no live resource that no release
	// owns (Change.Unowned) without TakeOwnership. A choice of one run.
	Federation bool `json:"-"`
	// PruneGuarded lets a federation run make the deletions and changes it
	// holds back otherwise (Change.Held). A choice of one run.
	PruneGuarded bool `json:"-"`
}

// SecretsKey is the key of the secrets of a resource in
// ApplyRequest.Secrets: "<kind>/<name>". A Variable and an auth method of
// one name each have their own.
func SecretsKey(kind resource.Kind, name string) string {
	return string(kind) + "/" + name
}

// Action is what a plan does to a resource.
type Action string

// The actions of a plan.
const (
	ActionCreate Action = "create"
	ActionUpdate Action = "update"
	ActionDelete Action = "delete"
)

// Change is one change of a plan.
type Change struct {
	Kind resource.Kind `json:"kind"`
	// Namespace is the namespace of the resource; empty for a kind of the
	// whole cluster (a namespace, a quota, an ACL policy).
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	Action    Action `json:"action"`
	// Owner is the release ("<namespace>/<name>") that owns the resource
	// now, when that is another one: an apply takes the resource over from
	// it, which it does only when asked to (ApplyRequest.Adopt).
	Owner string `json:"owner,omitempty"`
	// Unowned says that the resource exists in the cluster and that no
	// release and no tenant owns it, of a federation run's request
	// (ApplyRequest.Federation): an apply takes it over only when asked to
	// (ApplyRequest.TakeOwnership).
	Unowned bool `json:"unowned,omitempty"`
	// Held says that a federation run (ApplyRequest.Federation) holds the
	// change back, HeldReason why: the deletion or the change stops work (a
	// node pool, a namespace, an object whose deletion takes more than the
	// object with it, a NodeGroup that would shrink below its size or be
	// switched off).
	// The resource stays as it is, marked held in the status of the
	// release, until a run with PruneGuarded makes the change.
	Held       bool   `json:"held,omitempty"`
	HeldReason string `json:"held_reason,omitempty"`
	// Error is why the server would refuse the change, as its dry run
	// says: a job with policies the token does not hold, a resource it
	// rejects. Empty when the change would be made, and when it is not
	// checked (NotChecked).
	Error string `json:"error,omitempty"`
	// NotChecked says why the server did not check the change: the token
	// may not write (or read) the resource, as a token that may only read
	// plans (design 6.7). It is no refusal: a token that may write applies
	// the change, or the server refuses it then.
	NotChecked string `json:"not_checked,omitempty"`
	// Diff are the lines of what changes in a job, as the server's dry
	// run compares it; empty for the other kinds and for a new job.
	Diff []string `json:"diff,omitempty"`
}

// Plan is the server's answer to what an apply would change.
type Plan struct {
	Release ReleaseRef `json:"release"`
	// Changes are the changes per resource; none when nothing differs.
	Changes []Change `json:"changes"`
	// Warnings are what the server said of the plan, for the user: a
	// namespace the release creates, whose resources it could not check.
	Warnings []string `json:"warnings,omitempty"`
}

// DriftEntry is a resource of a release that differs in the cluster from
// what the current revision applied.
type DriftEntry struct {
	Kind resource.Kind `json:"kind"`
	Name string        `json:"name"`
	// Detail says what differs, in the words of the server.
	Detail string `json:"detail"`
}

// Drift is the result of the server's drift check of a release.
type Drift struct {
	Release ReleaseRef   `json:"release"`
	Entries []DriftEntry `json:"entries"`
}

// ReleaseReader reads the revisions of releases.
type ReleaseReader interface {
	// Current returns the current revision of a release, or an error
	// matching ErrNotFound when the release does not exist.
	Current(ctx context.Context, ref ReleaseRef) (Revision, error)
	// History returns the revisions of a release, newest first.
	History(ctx context.Context, ref ReleaseRef) ([]Revision, error)
	// Owned returns the current revisions of the releases a stack owns,
	// for prune (design 9.3).
	Owned(ctx context.Context, owner string) ([]Revision, error)
	// List returns the current revisions of the releases of a namespace,
	// for what a module requires to be installed (design 6.5).
	List(ctx context.Context, namespace string) ([]Revision, error)
}

// ReleasePlanner compares what a release should be with what the cluster
// holds.
type ReleasePlanner interface {
	// Plan returns what applying the request would change. It changes
	// nothing.
	Plan(ctx context.Context, req ApplyRequest) (Plan, error)
	// Drift returns the resources of a release that differ in the cluster
	// from its current revision.
	Drift(ctx context.Context, ref ReleaseRef) (Drift, error)
}

// ReleaseWriter changes releases. Each call runs under the server's lock of
// the release.
type ReleaseWriter interface {
	// Apply applies the request as a new revision and waits as its settings
	// say.
	Apply(ctx context.Context, req ApplyRequest) (Revision, error)
	// Rollback makes an earlier revision current again, as a new revision.
	Rollback(ctx context.Context, ref ReleaseRef, number uint64) (Revision, error)
	// Uninstall removes a release and its resources.
	Uninstall(ctx context.Context, ref ReleaseRef) error
}

// ReleaseForgetter is a release API that can forget a release. The engine
// asks it of the host of a federation run, which removes a release by
// applying it without resources, so that the servers hold what stops work
// (Change.Held), and then forgets the one that holds nothing.
type ReleaseForgetter interface {
	// Forget removes the record of a release, its revisions with it, and
	// deletes none of its resources: those the release still has are left
	// without a release.
	Forget(ctx context.Context, ref ReleaseRef) error
}

// Releases is the release API of the cluster: the releases of today's
// server, used as they are (design 2.1, 9.1).
type Releases interface {
	ReleaseReader
	ReleasePlanner
	ReleaseWriter
}
