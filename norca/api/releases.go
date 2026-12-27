// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"
)

// Pack releases: a Release records an installation of a pack with its
// revisions; the server applies the rendered resources of a pack in a fixed
// order, optionally atomically, with hooks and tests.

const (
	// ReleaseObjectGroup and ReleaseKind identify release objects in the
	// object API and in ACL rules (object "rigger.norca.io/Release").
	ReleaseObjectGroup  = "rigger.norca.io"
	ReleaseKind         = "Release"
	ReleaseRevisionKind = "ReleaseRevision"

	// Resource types of releases, in application order.
	ReleaseResourceSchedulerConfig    = "scheduler-config"
	ReleaseResourceAutopilotConfig    = "autopilot-config"
	ReleaseResourceQuota              = "quota"
	ReleaseResourceNodePool           = "node-pool"
	ReleaseResourceNamespace          = "namespace"
	ReleaseResourceACLPolicy          = "acl-policy"
	ReleaseResourceACLRole            = "acl-role"
	ReleaseResourceACLAuthMethod      = "acl-auth-method"
	ReleaseResourceACLBindingRule     = "acl-binding-rule"
	ReleaseResourceAdminNetworkPolicy = "admin-network-policy"
	ReleaseResourceNetworkPolicy      = "network-policy"
	ReleaseResourceServiceIntention   = "service-intention"
	ReleaseResourceVariable           = "variable"
	ReleaseResourceKVEntry            = "kv-entry"
	ReleaseResourceVolume             = "volume"
	ReleaseResourceObjectKind         = "object-kind"
	ReleaseResourceAdmissionPolicy    = "admission-policy"
	ReleaseResourceExternalService    = "external-service"
	ReleaseResourceObject             = "object"
	ReleaseResourceJob                = "job"

	// Release phases.
	ReleasePhasePending      = "pending"
	ReleasePhaseApplying     = "applying"
	ReleasePhaseDeployed     = "deployed"
	ReleasePhaseFailed       = "failed"
	ReleasePhaseRollingBack  = "rolling-back"
	ReleasePhaseSuperseded   = "superseded"
	ReleasePhaseUninstalling = "uninstalling"

	// Release conditions.
	ReleaseConditionReady          = "Ready"
	ReleaseConditionHooksSucceeded = "HooksSucceeded"
	ReleaseConditionDrifted        = "Drifted"

	// Reasons of the Ready condition of a release whose operation ended at
	// the approval gate of a job: AwaitingApproval (Unknown) while the
	// deployment waits, then Deployed (True), Rejected (False) or
	// DeploymentFailed (False), or Superseded (False) when a newer version
	// replaced the waiting one.
	ReleaseReadyDeployed         = "Deployed"
	ReleaseReadyAwaitingApproval = "AwaitingApproval"
	ReleaseReadyRejected         = "Rejected"
	ReleaseReadyDeploymentFailed = "DeploymentFailed"
	ReleaseReadySuperseded       = "Superseded"

	// Deletion propagation of releases.
	ReleasePropagationBackground = "background"
	ReleasePropagationOrphan     = "orphan"

	// Job meta keys of hooks.
	ReleaseMetaHook        = "pack.hook"
	ReleaseMetaHookWeight  = "pack.hook_weight"
	ReleaseMetaHookDelete  = "pack.hook_delete"
	ReleaseMetaHookTimeout = "pack.hook_timeout"
	ReleaseMetaRelease     = "pack.release"
)

// Release is an installation of a pack.
type Release struct {
	ID        string
	Namespace string
	Name      string

	Spec   *ReleaseSpec
	Status *ReleaseStatus

	CreateTime  int64
	ModifyTime  int64
	CreateIndex uint64
	ModifyIndex uint64
}

// ReleaseSpec is the desired state of a release.
type ReleaseSpec struct {
	Pack        *ReleasePack `json:"pack,omitempty"`
	Description string       `json:"description,omitempty"`
	Revision    uint64       `json:"revision"`
	MaxHistory  int          `json:"maxHistory"`
	Atomic      bool         `json:"atomic"`

	// Owner is the owner of the newest revision (a Rigger stack).
	Owner *ReleaseOwner `json:"owner,omitempty"`
}

// ReleaseOwner is the owner of a release: the Rigger stack that installed
// it. Kind is ReleaseOwnerKindStack.
type ReleaseOwner struct {
	Kind string `json:"kind"`
	// Namespace and Name are those of the stack.
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Version   string `json:"version,omitempty"`
	Source    string `json:"source,omitempty"`
	Part      string `json:"part,omitempty"`
}

// ReleaseOwnerKindStack is the kind of an owner that is a Rigger stack.
const ReleaseOwnerKindStack = "stack"

// The managers of a release (ReleasePack.Manager); empty is the pack
// manager.
const (
	ReleaseManagerPack   = "pack"
	ReleaseManagerRigger = "rigger"
)

// ReleaseVariablesSchema is the JSON Schema of the variables of a pack or of
// one of its dependencies (Pack is its path, such as "app.redis").
type ReleaseVariablesSchema struct {
	Pack   string `json:"pack"`
	Schema string `json:"schema"`
}

// ReleaseStatus is the observed state of a release.
type ReleaseStatus struct {
	Phase         string                `json:"phase"`
	Revision      uint64                `json:"revision"`
	Resources     []*ReleaseResourceRef `json:"resources,omitempty"`
	Conditions    []*ReleaseCondition   `json:"conditions,omitempty"`
	LastOperation *ReleaseOperation     `json:"lastOperation,omitempty"`
	LastTest      *ReleaseTestResult    `json:"lastTest,omitempty"`
}

// Condition returns the condition of the given type, or nil.
func (s *ReleaseStatus) Condition(t string) *ReleaseCondition {
	if s == nil {
		return nil
	}
	for _, c := range s.Conditions {
		if c != nil && c.Type == t {
			return c
		}
	}
	return nil
}

// ReleasePack describes the pack of a release.
type ReleasePack struct {
	Name          string                  `json:"name"`
	Version       string                  `json:"version,omitempty"`
	Registry      string                  `json:"registry,omitempty"`
	Path          string                  `json:"path,omitempty"`
	Source        string                  `json:"source,omitempty"`
	Ref           string                  `json:"ref,omitempty"`
	Digest        string                  `json:"digest,omitempty"`
	Signer        string                  `json:"signer,omitempty"`
	Signatures    []*ReleasePackSignature `json:"signatures,omitempty"`
	TrustedSigner string                  `json:"trustedSigner,omitempty"`
	// ServerRendered reports that the servers evaluated the release: of a
	// package they checked, or of a stack or module they fetched by its
	// name. It says who evaluated it, not where its content came from. It
	// is set by the server.
	ServerRendered bool                 `json:"serverRendered,omitempty"`
	Requires       *ReleasePackRequires `json:"requires,omitempty"`
	// Manager is the package manager that applied the revision
	// (ReleaseManagerPack, ReleaseManagerRigger; empty: pack), and Commit
	// the git commit a Rigger module was fetched at.
	Manager string `json:"manager,omitempty"`
	Commit  string `json:"commit,omitempty"`
}

// ReleasePackSignature is a cosign signature of the pack digest.
type ReleasePackSignature struct {
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}

// ReleasePackRequires are the requirements of a pack on the servers.
type ReleasePackRequires struct {
	Norca    string   `json:"norca,omitempty"`
	Features []string `json:"features,omitempty"`
}

// ReleaseResourceRef identifies a resource of a release.
type ReleaseResourceRef struct {
	Type        string `json:"type"`
	Namespace   string `json:"namespace,omitempty"`
	Name        string `json:"name"`
	Hook        string `json:"hook,omitempty"`
	JobType     string `json:"jobType,omitempty"`
	ModifyIndex uint64 `json:"modifyIndex,omitempty"`
	Version     uint64 `json:"version,omitempty"`
	Hash        string `json:"hash,omitempty"`

	// Fields are the fields of a scheduler or autopilot configuration the
	// release owns.
	Fields []string `json:"fields,omitempty"`

	// KVEntry is the Variables path, the backend and the create-only mark
	// of a key of the Consul KV; Name is "<path>/<key>".
	KVEntry *ReleaseKVEntryRef `json:"kvEntry,omitempty"`
}

// ReleaseCondition is a condition of a release.
type ReleaseCondition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason,omitempty"`
	Message            string `json:"message,omitempty"`
	LastTransitionTime string `json:"lastTransitionTime,omitempty"`
}

// ReleaseOperation describes an operation on a release.
type ReleaseOperation struct {
	Action     string   `json:"action"`
	Revision   uint64   `json:"revision,omitempty"`
	User       string   `json:"user,omitempty"`
	StartTime  string   `json:"startTime,omitempty"`
	EndTime    string   `json:"endTime,omitempty"`
	Error      string   `json:"error,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
	RolledBack bool     `json:"rolledBack,omitempty"`

	// PurgeSecrets reports that the request agreed to the deletion of the
	// secrets of the namespaces the operation deletes.
	PurgeSecrets bool `json:"purgeSecrets,omitempty"`

	// ID identifies the operation: a UUID set when it records its start.
	ID string `json:"id,omitempty"`
}

// ReleaseTestResult is the result of the test hooks of a release.
type ReleaseTestResult struct {
	Revision  uint64               `json:"revision"`
	StartTime string               `json:"startTime,omitempty"`
	EndTime   string               `json:"endTime,omitempty"`
	Succeeded bool                 `json:"succeeded"`
	Hooks     []*ReleaseHookResult `json:"hooks,omitempty"`
}

// ReleaseHookResult is the result of a hook job.
type ReleaseHookResult struct {
	Phase     string `json:"phase"`
	Namespace string `json:"namespace"`
	Job       string `json:"job"`
	Status    string `json:"status"`
	Message   string `json:"message,omitempty"`
}

// ReleaseRevision is an immutable revision of a release.
type ReleaseRevision struct {
	Namespace string
	Release   string
	Revision  uint64
	Spec      *ReleaseRevisionSpec
	Status    *ReleaseRevisionStatus

	// Resources are only returned by Revision.
	Resources []*ReleaseResource

	CreateIndex uint64
	ModifyIndex uint64
}

// ReleaseRevisionSpec is the content of a revision.
type ReleaseRevisionSpec struct {
	Release     string                `json:"release"`
	Revision    uint64                `json:"revision"`
	Action      string                `json:"action"`
	RollbackOf  uint64                `json:"rollbackOf,omitempty"`
	Pack        *ReleasePack          `json:"pack,omitempty"`
	Description string                `json:"description,omitempty"`
	Values      map[string]any        `json:"values,omitempty"`
	ValuesHash  string                `json:"valuesHash,omitempty"`
	InputDigest string                `json:"inputDigest,omitempty"`
	Owner       *ReleaseOwner         `json:"owner,omitempty"`
	Resources   []*ReleaseResourceRef `json:"resources,omitempty"`

	VariablesSchemas []*ReleaseVariablesSchema `json:"variablesSchemas,omitempty"`

	// Sources are the sources of the stack or module the servers evaluated
	// the revision of, as they checked them; only of a pack they rendered.
	Sources []*ReleaseSource `json:"sources,omitempty"`

	ContentDigest string `json:"contentDigest"`
	User          string `json:"user,omitempty"`
	CreateTime    string `json:"createTime,omitempty"`
}

// ReleaseSource is a module or a part of what the servers evaluated a
// release of, as they checked it.
type ReleaseSource struct {
	// Kind is registry, published, git, oci or local.
	Kind string `json:"kind"`
	// Source is the address, without credentials.
	Source  string `json:"source"`
	Version string `json:"version,omitempty"`
	// Signed is set for a source a key the servers hold signed.
	Signed bool `json:"signed"`
}

// ReleaseRevisionStatus is the state of a revision.
type ReleaseRevisionStatus struct {
	Phase   string               `json:"phase"`
	Message string               `json:"message,omitempty"`
	Hooks   []*ReleaseHookResult `json:"hooks,omitempty"`
}

// ReleaseResource is a rendered resource of a pack. Exactly one payload
// matching Type is set.
type ReleaseResource struct {
	Type   string
	Source string `json:",omitempty"`

	SchedulerConfig    *ReleaseSchedulerConfig `json:",omitempty"`
	AutopilotConfig    *ReleaseAutopilotConfig `json:",omitempty"`
	Namespace          *Namespace              `json:",omitempty"`
	Quota              *QuotaSpec              `json:",omitempty"`
	NodePool           *NodePool               `json:",omitempty"`
	ACLPolicy          *ACLPolicy              `json:",omitempty"`
	ACLRole            *ACLRole                `json:",omitempty"`
	ACLAuthMethod      *ACLAuthMethod          `json:",omitempty"`
	ACLBindingRule     *ACLBindingRule         `json:",omitempty"`
	AdminNetworkPolicy *AdminNetworkPolicy     `json:",omitempty"`
	NetworkPolicy      *NetworkPolicy          `json:",omitempty"`
	ServiceIntention   *ServiceIntention       `json:",omitempty"`
	Variable           *Variable               `json:",omitempty"`
	KVEntry            *ReleaseKVEntry         `json:",omitempty"`
	Volume             *CSIVolume              `json:",omitempty"`
	ObjectKind         *ObjectKind             `json:",omitempty"`
	AdmissionPolicy    *AdmissionPolicy        `json:",omitempty"`
	ExternalService    *ExternalServiceItem    `json:",omitempty"`
	Object             *CustomObject           `json:",omitempty"`
	Job                *Job                    `json:",omitempty"`
	Submission         *JobSubmission          `json:",omitempty"`

	// SecretKeys are Variables items whose values are not stored in the
	// release; supply them with ReleaseApplyRequest.Secrets.
	SecretKeys []string `json:",omitempty"`
}

// ReleaseVariableSecret carries secret Variables items.
type ReleaseVariableSecret struct {
	Namespace string
	Path      string
	Items     map[string]string
}

// ReleaseAuthMethodSecret carries the OIDC client secret of an ACL auth
// method of a release (by its name). The servers apply it and never store
// it in the release.
type ReleaseAuthMethodSecret struct {
	Name             string
	OIDCClientSecret string
}

// ReleaseVolumeSecret carries the secrets of a CSI volume of a release (by
// its namespace and ID). The servers apply them and never store them in the
// release.
type ReleaseVolumeSecret struct {
	Namespace string
	ID        string
	Secrets   CSISecrets
}

// ReleaseApplyRequest installs, upgrades or plans a release in the region
// of the request.
type ReleaseApplyRequest struct {
	Pack        *ReleasePack
	Description string
	Values      map[string]any
	ValuesHash  string
	Resources   []*ReleaseResource
	Secrets     []*ReleaseVariableSecret

	// AuthMethodSecrets are the OIDC client secrets of the auth methods of
	// Resources; an auth method without one keeps the secret it has.
	AuthMethodSecrets []*ReleaseAuthMethodSecret `json:",omitempty"`

	// VolumeSecrets are the secrets of the CSI volumes of Resources; a
	// volume without them keeps the secrets it has.
	VolumeSecrets []*ReleaseVolumeSecret `json:",omitempty"`

	// Atomic restores the previous state on failure; nil lets the
	// namespace decide (production namespaces are atomic).
	Atomic *bool

	// Wait waits up to Timeout for the deployments of the jobs.
	Wait    bool
	Timeout time.Duration

	TakeOwnership bool
	MaxHistory    int

	// RecordOnly records resources the client applied itself.
	RecordOnly bool

	// VariablesSchemas are the variables schemas of the pack and its
	// dependencies; the servers validate VariableValues (the effective
	// values by pack path, never stored) against them.
	VariablesSchemas []*ReleaseVariablesSchema
	VariableValues   map[string]map[string]any

	// Owner is the owner of the release (a Rigger stack); InputDigest the
	// digest of what Rigger applies, stored in the revision.
	Owner       *ReleaseOwner `json:",omitempty"`
	InputDigest string        `json:",omitempty"`

	// Adopt lets the request take over a release another manager applied
	// or another stack owns.
	Adopt bool `json:",omitempty"`

	// PurgeSecrets deletes the secrets and the secret engines of a namespace
	// that the release no longer has with the namespace. Without it an apply
	// that would delete such a namespace changes nothing and fails.
	PurgeSecrets bool `json:",omitempty"`
}

// ReleaseApplyResponse is the result of an apply, plan or rollback.
type ReleaseApplyResponse struct {
	Release  *Release
	Revision uint64
	Changes  []*ReleaseResourceChange
	Warnings []string
	WriteMeta
}

// ReleaseResourceChange is a planned or performed change.
type ReleaseResourceChange struct {
	Type      string
	Namespace string
	Name      string
	Action    string
	Hook      string
	Owner     string
	JobDiff   *JobDiff
	Error     string
	// NotChecked is set, with Error, when the dry run did not check the
	// change only because the token may not write (or read) the resource.
	NotChecked string `json:",omitempty"`
	// Purge says, for the planned deletion of a namespace, which secrets and
	// secret engines go with it ("2 secret(s), 1 secret engine(s)"): only
	// with PurgeSecrets of the request. Error is set without it.
	Purge string `json:",omitempty"`
}

// ReleaseRollbackRequest rolls back to a revision (0: the previous one).
type ReleaseRollbackRequest struct {
	Revision uint64
	Atomic   *bool
	Wait     bool
	Timeout  time.Duration
	DryRun   bool
	// Adopt lets the rollback restore a revision of another manager or
	// owner.
	Adopt bool `json:",omitempty"`
}

// ReleaseDeleteOptions are the options of an uninstall.
type ReleaseDeleteOptions struct {
	// Propagation is "background" (delete the resources) or "orphan".
	Propagation string
	NoHooks     bool
	Timeout     time.Duration
	// PurgeSecrets deletes the secrets and the secret engines of the
	// namespaces of the release with them. Without it the uninstall of a
	// release with such a namespace changes nothing and fails.
	PurgeSecrets bool
	// DryRun answers what the uninstall would delete, without changing
	// anything.
	DryRun bool
}

// ReleaseDeleteResponse is the result of an uninstall.
type ReleaseDeleteResponse struct {
	Release *Release
	Changes []*ReleaseResourceChange
	WriteMeta
}

// ReleaseDriftResponse is the result of a drift check.
type ReleaseDriftResponse struct {
	Drifted   bool
	Revision  uint64
	Resources []*ReleaseDriftEntry
}

// ReleaseDriftEntry is a resource that drifted from the revision.
type ReleaseDriftEntry struct {
	Type      string `json:"type"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	Reason    string `json:"reason"`
}

// ErrReleasesNotSupported is returned when the servers have no release API.
var ErrReleasesNotSupported = errors.New("the servers do not support releases")

// Releases is used to manage pack releases.
type Releases struct {
	client *Client
}

// Releases returns a handle on the release endpoints.
func (c *Client) Releases() *Releases {
	return &Releases{client: c}
}

func releasePath(name string, sub ...string) string {
	p := "/v1/release/" + url.PathEscape(name)
	for _, s := range sub {
		p += "/" + s
	}
	return p
}

// Supported reports whether the servers provide the release API.
func (r *Releases) Supported(q *QueryOptions) (bool, error) {
	var resp []*Release
	_, err := r.client.query("/v1/releases", &resp, q)
	if err == nil {
		return true, nil
	}
	var uerr UnexpectedResponseError
	if errors.As(err, &uerr) && (uerr.StatusCode() == 404 || uerr.StatusCode() == 405) {
		return false, nil
	}
	return false, err
}

// List lists the releases of the namespace ("*" for all).
func (r *Releases) List(q *QueryOptions) ([]*Release, *QueryMeta, error) {
	var resp []*Release
	qm, err := r.client.query("/v1/releases", &resp, q)
	if err != nil {
		return nil, nil, err
	}
	return resp, qm, nil
}

// Info returns a release.
func (r *Releases) Info(name string, q *QueryOptions) (*Release, *QueryMeta, error) {
	var resp Release
	qm, err := r.client.query(releasePath(name), &resp, q)
	if err != nil {
		return nil, nil, err
	}
	return &resp, qm, nil
}

// Apply installs or upgrades a release.
func (r *Releases) Apply(name string, req *ReleaseApplyRequest, w *WriteOptions) (*ReleaseApplyResponse, *WriteMeta, error) {
	var resp ReleaseApplyResponse
	wm, err := r.client.put(releasePath(name), req, &resp, w)
	if err != nil {
		return nil, nil, err
	}
	return &resp, wm, nil
}

// Plan plans an install or upgrade without changing anything.
func (r *Releases) Plan(name string, req *ReleaseApplyRequest, w *WriteOptions) (*ReleaseApplyResponse, *WriteMeta, error) {
	var resp ReleaseApplyResponse
	wm, err := r.client.post(releasePath(name, "plan"), req, &resp, w)
	if err != nil {
		return nil, nil, err
	}
	return &resp, wm, nil
}

// History lists the revisions of a release, newest first.
func (r *Releases) History(name string, q *QueryOptions) ([]*ReleaseRevision, *QueryMeta, error) {
	var resp []*ReleaseRevision
	qm, err := r.client.query(releasePath(name, "history"), &resp, q)
	if err != nil {
		return nil, nil, err
	}
	return resp, qm, nil
}

// Revision returns a revision with its resources.
func (r *Releases) Revision(name string, revision uint64, q *QueryOptions) (*ReleaseRevision, *QueryMeta, error) {
	var resp ReleaseRevision
	qm, err := r.client.query(releasePath(name, "revision", strconv.FormatUint(revision, 10)), &resp, q)
	if err != nil {
		return nil, nil, err
	}
	return &resp, qm, nil
}

// Rollback applies an earlier revision as a new revision.
func (r *Releases) Rollback(name string, req *ReleaseRollbackRequest, w *WriteOptions) (*ReleaseApplyResponse, *WriteMeta, error) {
	if req == nil {
		req = &ReleaseRollbackRequest{}
	}
	var resp ReleaseApplyResponse
	wm, err := r.client.post(releasePath(name, "rollback"), req, &resp, w)
	if err != nil {
		return nil, nil, err
	}
	return &resp, wm, nil
}

// Test runs the test hooks of a release.
func (r *Releases) Test(name string, timeout time.Duration, w *WriteOptions) (*ReleaseTestResult, *WriteMeta, error) {
	path := releasePath(name, "test")
	if timeout > 0 {
		path += "?timeout=" + url.QueryEscape(timeout.String())
	}
	var resp ReleaseTestResult
	wm, err := r.client.post(path, nil, &resp, w)
	if err != nil {
		return nil, nil, err
	}
	return &resp, wm, nil
}

// Drift checks a release for drift now.
func (r *Releases) Drift(name string, w *WriteOptions) (*ReleaseDriftResponse, *WriteMeta, error) {
	var resp ReleaseDriftResponse
	wm, err := r.client.post(releasePath(name, "drift"), nil, &resp, w)
	if err != nil {
		return nil, nil, err
	}
	return &resp, wm, nil
}

// Delete uninstalls a release.
func (r *Releases) Delete(name string, opts *ReleaseDeleteOptions, w *WriteOptions) (*ReleaseDeleteResponse, *WriteMeta, error) {
	path := releasePath(name)
	if opts != nil {
		v := url.Values{}
		if opts.Propagation != "" {
			v.Set("propagation", opts.Propagation)
		}
		if opts.NoHooks {
			v.Set("no_hooks", "true")
		}
		if opts.Timeout > 0 {
			v.Set("timeout", opts.Timeout.String())
		}
		if opts.PurgeSecrets {
			v.Set("purge_secrets", "true")
		}
		if opts.DryRun {
			v.Set("dry_run", "true")
		}
		if len(v) > 0 {
			path += "?" + v.Encode()
		}
	}
	var resp ReleaseDeleteResponse
	wm, err := r.client.delete(path, nil, &resp, w)
	if err != nil {
		return nil, nil, err
	}
	return &resp, wm, nil
}

// String returns "type namespace/name" of a resource reference.
func (r *ReleaseResourceRef) String() string {
	if r.Namespace != "" {
		return fmt.Sprintf("%s %s/%s", r.Type, r.Namespace, r.Name)
	}
	return fmt.Sprintf("%s %s", r.Type, r.Name)
}
