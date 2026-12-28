// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"time"
)

// The registries of Rigger, the package manager: objects of the kind
// rigger.norca.io/Registry, synced when someone asks for it.
const (
	RiggerObjectGroup    = "rigger.norca.io"
	RiggerRegistryKind   = "Registry"
	RiggerGlobalRegistry = "global"
)

// RiggerRegistry is a registry of Rigger: the global registry or a registry
// repository.
type RiggerRegistry struct {
	Name   string               `json:"name"`
	Spec   RiggerRegistrySpec   `json:"spec"`
	Status RiggerRegistryStatus `json:"status"`
	// ModifyIndex is the index of the object, for a check-and-set write.
	ModifyIndex uint64 `json:"-"`
}

// RiggerRegistrySpec is what a registry is.
type RiggerRegistrySpec struct {
	// Type is global (the registry global only) or git.
	Type        string                    `json:"type"`
	Source      string                    `json:"source"`
	TrustedKeys []string                  `json:"trustedKeys,omitempty"`
	AuthSecret  *RiggerRegistryAuthSecret `json:"authSecret,omitempty"`
	// Display is catalog (the UI shows every module and stack) or selected
	// (only those of Selected).
	Display  string              `json:"display,omitempty"`
	Selected []RiggerRegistryRef `json:"selected,omitempty"`
}

// RiggerRegistryAuthSecret names the Variable with the credentials of a
// registry.
type RiggerRegistryAuthSecret struct {
	Namespace string `json:"namespace,omitempty"`
	Path      string `json:"path"`
}

// RiggerRegistryStatus is what the last sync found.
type RiggerRegistryStatus struct {
	Phase          string               `json:"phase,omitempty"`
	Message        string               `json:"message,omitempty"`
	LastSyncedAt   string               `json:"lastSyncedAt,omitempty"`
	LastGoodSyncAt string               `json:"lastGoodSyncAt,omitempty"`
	Source         string               `json:"source,omitempty"`
	Commit         string               `json:"commit,omitempty"`
	Modules        int                  `json:"modules,omitempty"`
	Stacks         int                  `json:"stacks,omitempty"`
	Shown          []RiggerRegistryItem `json:"shown,omitempty"`
	Missing        []RiggerRegistryRef  `json:"missing,omitempty"`
}

// RiggerRegistryRef names a module or stack of a registry: module or stack,
// the namespace (none in a registry repository) and the name.
type RiggerRegistryRef struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

// String is "module acme/nats", "stack web".
func (r RiggerRegistryRef) String() string {
	if r.Namespace == "" {
		return r.Kind + " " + r.Name
	}

	return r.Kind + " " + r.Namespace + "/" + r.Name
}

// RiggerRegistryItem is a module or stack of a registry and its versions,
// the newest first.
type RiggerRegistryItem struct {
	RiggerRegistryRef
	Versions []string `json:"versions"`
	// Description, Category, Keywords and License are those of the newest
	// version.
	Description string   `json:"description,omitempty"`
	Category    string   `json:"category,omitempty"`
	Keywords    []string `json:"keywords,omitempty"`
	License     string   `json:"license,omitempty"`
}

// RiggerRegistryQuery is a search of a registry.
type RiggerRegistryQuery struct {
	// Kind is module or stack; empty finds both.
	Kind string
	// Text is found in "namespace/name" or in the description.
	Text string
	// Category keeps one category; Keyword the items with the keyword.
	Category, Keyword string
	Offset, Limit     int
}

// RiggerRegistrySearch is a page of a search.
type RiggerRegistrySearch struct {
	Items []RiggerRegistryItem
	// Total is how many match in all; Commit is the commit searched.
	Total  int
	Commit string
}

// Rigger is the client of the endpoints of Rigger.
type Rigger struct {
	client *Client
}

// Rigger returns the client of the endpoints of Rigger.
func (c *Client) Rigger() *Rigger {
	return &Rigger{client: c}
}

// RiggerRegistryFromObject reads a registry from its object.
func RiggerRegistryFromObject(obj *CustomObject) (*RiggerRegistry, error) {
	reg := &RiggerRegistry{Name: obj.Name, ModifyIndex: obj.ModifyIndex}

	for _, part := range []struct {
		from map[string]any
		to   any
	}{{obj.Spec, &reg.Spec}, {obj.Status, &reg.Status}} {
		if len(part.from) == 0 {
			continue
		}

		data, err := json.Marshal(part.from)
		if err != nil {
			return nil, err
		}

		if err := json.Unmarshal(data, part.to); err != nil {
			return nil, fmt.Errorf("registry %q: %w", obj.Name, err)
		}
	}

	return reg, nil
}

// Registries lists the registries of Rigger.
func (r *Rigger) Registries(q *QueryOptions) ([]*RiggerRegistry, *QueryMeta, error) {
	objs, qm, err := r.client.Objects().List(RiggerObjectGroup, RiggerRegistryKind, nil, q)
	if err != nil {
		return nil, nil, err
	}

	out := make([]*RiggerRegistry, 0, len(objs))

	for _, obj := range objs {
		reg, err := RiggerRegistryFromObject(obj)
		if err != nil {
			return nil, nil, err
		}

		out = append(out, reg)
	}

	return out, qm, nil
}

// Registry reads one registry.
func (r *Rigger) Registry(name string, q *QueryOptions) (*RiggerRegistry, *QueryMeta, error) {
	obj, qm, err := r.client.Objects().Get(RiggerObjectGroup, RiggerRegistryKind, name, q)
	if err != nil {
		return nil, nil, err
	}

	reg, err := RiggerRegistryFromObject(obj)

	return reg, qm, err
}

// SetSelected writes what a registry shows in the UI, with a check-and-set
// on the registry as it was read (reg.ModifyIndex). The UI changes at the
// next sync.
func (r *Rigger) SetSelected(reg *RiggerRegistry, selected []RiggerRegistryRef, w *WriteOptions) (*WriteMeta, error) {
	obj, _, err := r.client.Objects().Get(RiggerObjectGroup, RiggerRegistryKind, reg.Name, w.queryOptions())
	if err != nil {
		return nil, err
	}

	spec := reg.Spec
	spec.Selected = selected

	data, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}

	obj.Spec = map[string]any{}
	if err := json.Unmarshal(data, &obj.Spec); err != nil {
		return nil, err
	}

	_, wm, err := r.client.Objects().Apply(obj, &ObjectWriteOptions{CAS: &reg.ModifyIndex}, w)

	return wm, err
}

// SyncRegistry fetches the source of a registry now and returns it with
// what the sync found and its new ModifyIndex.
func (r *Rigger) SyncRegistry(name string, w *WriteOptions) (*RiggerRegistry, *WriteMeta, error) {
	var out RiggerRegistry

	wm, err := r.client.put("/v1/rigger/registry/"+url.PathEscape(name)+"/sync", nil, &out, w)
	if err != nil {
		return nil, nil, err
	}
	// The answer has the index of the write of the registry, not in its body.
	out.ModifyIndex = wm.LastIndex

	return &out, wm, nil
}

// SearchRegistry searches the index of a registry at the commit of its last
// good sync.
func (r *Rigger) SearchRegistry(name string, query *RiggerRegistryQuery, q *QueryOptions) (*RiggerRegistrySearch, *QueryMeta, error) {
	v := url.Values{}

	if query != nil {
		if query.Kind != "" {
			v.Set("kind", query.Kind)
		}

		if query.Text != "" {
			v.Set("text", query.Text)
		}

		if query.Category != "" {
			v.Set("category", query.Category)
		}

		if query.Keyword != "" {
			v.Set("keyword", query.Keyword)
		}

		if query.Offset > 0 {
			v.Set("offset", strconv.Itoa(query.Offset))
		}

		if query.Limit > 0 {
			v.Set("limit", strconv.Itoa(query.Limit))
		}
	}

	path := "/v1/rigger/registry/" + url.PathEscape(name) + "/search"
	if len(v) > 0 {
		path += "?" + v.Encode()
	}

	var out RiggerRegistrySearch

	qm, err := r.client.query(path, &out, q)
	if err != nil {
		return nil, nil, err
	}

	return &out, qm, nil
}

// RiggerInstallRequest installs or upgrades one release of a module: one of
// a synced registry (Registry, Module, Version constraint), or a local one
// sent as files (Files, the archive of rigger Module.Archive).
type RiggerInstallRequest struct {
	Release  string
	Registry string
	// Module is <namespace>/<name> in the global registry, <name> in a
	// registry repository.
	Module  string
	Version string
	Files   []byte
	// Values are the values of the variables, as a values file (HCL);
	// ValuesJSON the same as one JSON object, as a form sends them. One of
	// them at most.
	Values     string
	ValuesJSON json.RawMessage `json:",omitempty"`
	Adopt      bool
	// PurgeSecrets deletes the secrets and the secret engines of a namespace
	// that the release no longer has with it (RiggerChange.Purge). An
	// install that would do so without it changes nothing.
	PurgeSecrets bool `json:",omitempty"`
	// Timeout bounds the wait until the release is ready; 0 leaves it to
	// the servers.
	Timeout time.Duration
}

// RiggerModuleRef is the module a release records.
type RiggerModuleRef struct {
	Name    string `json:"name"`
	Source  string `json:"source"`
	Version string `json:"version"`
	Ref     string `json:"ref,omitempty"`
	// Commit is the git commit the module was fetched at.
	Commit  string   `json:"commit,omitempty"`
	Digest  string   `json:"digest"`
	Signers []string `json:"signers,omitempty"`
	// Requires are the requirements of the module on the cluster.
	Requires *RiggerModuleRequires `json:"requires,omitempty"`
	// Signatures are the signatures of the digest, verified or not.
	Signatures []RiggerSignature `json:"signatures,omitempty"`
}

// RiggerModuleRequires are what a module requires of the cluster.
type RiggerModuleRequires struct {
	// Norca is a version constraint on the cluster, such as ">= 0.3.0".
	Norca string `json:"norca,omitempty"`
	// Features are features the cluster must announce.
	Features []string `json:"features,omitempty"`
	// Modules are modules a stack must install next to the module.
	Modules []RiggerRequiredModule `json:"modules,omitempty"`
}

// RiggerRequiredModule is a module that must be installed next to another.
type RiggerRequiredModule struct {
	// Name is the name of the module, or one of the requiring module's own
	// for it when Source is set.
	Name string `json:"name"`
	// Source is the address of the module; empty means the module Name of
	// the same registry.
	Source string `json:"source,omitempty"`
	// Version is a version constraint.
	Version string `json:"version,omitempty"`
	// When is the variable that makes the requirement apply; empty for
	// always.
	When string `json:"when,omitempty"`
}

// RiggerSignature is a signed statement about the digest of a module.
type RiggerSignature struct {
	Payload   string `json:"payload"`
	Signature string `json:"signature"`
}

// RiggerChange is what an apply would change of a resource.
type RiggerChange struct {
	Kind string `json:"kind"`
	// Namespace is the namespace of the resource; empty for a kind of the
	// whole cluster.
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	Action    string `json:"action"`
	// Owner is the release ("<namespace>/<name>") the apply takes the
	// resource over from, or RiggerUnowned for a resource that exists and
	// that no release owns: either is taken over only with Adopt.
	Owner string `json:"owner,omitempty"`
	// Error is why the servers would refuse the change; empty when it would
	// be made, and when it is not checked (NotChecked).
	Error string `json:"error,omitempty"`
	// NotChecked says why the servers did not check the change: the token
	// may not write (or read) the resource. It is no refusal: a token that
	// may write applies the change, or the servers refuse it then.
	NotChecked string `json:"not_checked,omitempty"`
	// Purge says which secrets and secret engines go with a namespace the
	// change deletes, as counts ("2 secret(s), 1 secret engine(s)"): only
	// with PurgeSecrets.
	Purge string `json:"purge,omitempty"`
	// Diff are the lines of what changes in a job; empty for the other
	// kinds and for a new job.
	Diff []string `json:"diff,omitempty"`
}

// RiggerUnowned is the Owner of a change of a resource that exists and that
// no release owns.
const RiggerUnowned = "(no release)"

// RiggerModuleOrigin is where a module of a registry came from and what
// verified it.
type RiggerModuleOrigin struct {
	Source     string   `json:"source"`
	Version    string   `json:"version"`
	Repository string   `json:"repository,omitempty"`
	Ref        string   `json:"ref,omitempty"`
	Commit     string   `json:"commit,omitempty"`
	Digest     string   `json:"digest"`
	Signers    []string `json:"signers,omitempty"`
	// Signatures is how many signatures the version carries, verified or
	// not.
	Signatures int      `json:"signatures,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
}

// RiggerInstallResponse is the plan of an install, and the revision an apply
// made.
type RiggerInstallResponse struct {
	Action   string
	Module   RiggerModuleRef
	Changes  []RiggerChange
	Revision uint64
	// Origin is nil for a local module.
	Origin   *RiggerModuleOrigin
	Warnings []string
	// NextSteps is the text of the output next_steps of the module, for
	// its user after an apply; empty for a plan, for a module without the
	// output, and for a sensitive one.
	NextSteps string `json:",omitempty"`
	// Gate says which deployments of the release an apply made wait for
	// an operator's approval; empty for a plan and when none waits.
	Gate string `json:",omitempty"`
}

// RiggerModuleDetail is what an install form needs of a version of a module
// of a registry.
type RiggerModuleDetail struct {
	Origin     *RiggerModuleOrigin
	Metadata   map[string]any
	Readme     string
	Variables  []map[string]any
	Tabs       []map[string]any
	FormSchema map[string]any
	// Versions are the versions of the module, the newest first.
	Versions []string
	// Meets reports whether the cluster meets the requirements of the
	// version; Unmet lists what it lacks.
	Meets bool
	Unmet []string
	Icon  bool
}

// RiggerStackDetail is what the form of a published stack of a registry
// needs of a version: Source is the address to apply it by (with its
// version), FormSchema the form of its variables.
type RiggerStackDetail struct {
	Source     string
	Metadata   map[string]any
	Readme     string
	FormSchema map[string]any
	// Versions are the versions of the stack, the newest first.
	Versions []string
	Meets    bool
	Unmet    []string
	Warnings []string
}

// StackDetail reads a version (a constraint; the newest when empty) of a
// published stack of a registry.
func (r *Rigger) StackDetail(registry, stack, version string, q *QueryOptions) (*RiggerStackDetail, *QueryMeta, error) {
	var out RiggerStackDetail

	qm, err := r.client.query(riggerModulePath(registry, "stack", stack, version), &out, riggerQueryOptions(q))
	if err != nil {
		return nil, nil, riggerError(err)
	}

	return &out, qm, nil
}

// Install plans (plan) or applies one release of a module.
func (r *Rigger) Install(req *RiggerInstallRequest, plan bool, w *WriteOptions) (*RiggerInstallResponse, *WriteMeta, error) {
	path := "/v1/rigger/install"
	if plan {
		path += "?plan=true"
	}

	var out RiggerInstallResponse

	wm, err := r.client.put(path, req, &out, riggerWriteOptions(w))
	if err != nil {
		return nil, nil, riggerError(err)
	}

	return &out, wm, nil
}

// ModuleDetail reads a version of a module of a registry: the newest that
// meets the constraint version (empty: the newest).
func (r *Rigger) ModuleDetail(registry, module, version string, q *QueryOptions) (*RiggerModuleDetail, *QueryMeta, error) {
	var out RiggerModuleDetail

	qm, err := r.client.query(riggerModulePath(registry, "module", module, version), &out, riggerQueryOptions(q))
	if err != nil {
		return nil, nil, riggerError(err)
	}

	return &out, qm, nil
}

// Icon reads the icon of a version of a module of a registry: a PNG.
func (r *Rigger) Icon(registry, module, version string, q *QueryOptions) ([]byte, error) {
	body, err := r.client.rawQuery(riggerModulePath(registry, "icon", module, version), q)
	if err != nil {
		return nil, err
	}

	defer body.Close()

	return io.ReadAll(body)
}

func riggerModulePath(registry, action, module, version string) string {
	v := url.Values{"name": {module}}
	if version != "" {
		v.Set("version", version)
	}

	return "/v1/rigger/registry/" + url.PathEscape(registry) + "/" + action + "?" + v.Encode()
}
