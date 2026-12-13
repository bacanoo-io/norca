// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"net/url"
	"strconv"
	"time"
)

// RiggerOperationKind is the kind of an operation of Rigger on a stack.
const RiggerOperationKind = "Operation"

// RiggerStackRequest names a stack and what to do with it: a published stack
// (Source: <namespace>/<name> of the global registry, or a git address;
// Version: a constraint), or a local stack sent as files (Files: the archive
// of rigger Stack.Archive). The namespace of the write options is the
// namespace of the stack.
type RiggerStackRequest struct {
	Source  string
	Version string
	Files   []byte
	// Values are the values of the variables, as a values file (HCL);
	// ValuesJSON the same as one JSON object, as a form sends them. One of
	// them at most.
	Values     string
	ValuesJSON json.RawMessage `json:",omitempty"`
	Prune      bool
	Adopt      bool
	// Origin is where the files of the stack came from; only with Files.
	Origin *RiggerStackOrigin `json:",omitempty"`
	// Federation runs the configuration package of the federation in the
	// region of the servers: the stack federation of the namespace
	// norca-system, which names no region; its plan and its apply must
	// render a configuration package.
	Federation bool
	// PruneGuarded lets a federation run with Prune remove the resources an
	// apply holds back because removing them stops work.
	PruneGuarded bool
	// FederationObject names the package object a federation run applies,
	// <epoch>.<version>-<digest>; only with Federation.
	FederationObject string
}

// RiggerStackOrigin is where a stack sent as files came from: the
// repository its sender fetched it from, as the sender says. The servers
// record it in the operation, and the commit in the releases of the stack's
// own modules; they verify nothing of it.
type RiggerStackOrigin struct {
	// Repository is the address of the repository, without credentials.
	Repository string `json:"repository,omitempty"`
	// Ref is the branch or the tag.
	Ref string `json:"ref,omitempty"`
	// Commit is the commit: 7 to 64 hexadecimal digits.
	Commit string `json:"commit,omitempty"`
	// Signer is who signed the commit or the tag, when the sender verified
	// a signature.
	Signer string `json:"signer,omitempty"`
}

// RiggerReleaseRef names a release.
type RiggerReleaseRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// RiggerReleasePlan is what a plan of a stack does to a release.
type RiggerReleasePlan struct {
	Release   RiggerReleaseRef `json:"release"`
	Action    string           `json:"action"`
	Module    RiggerModuleRef  `json:"module"`
	Digest    string           `json:"digest,omitempty"`
	Revision  uint64           `json:"revision,omitempty"`
	Changes   []RiggerChange   `json:"changes,omitempty"`
	DependsOn []string         `json:"depends_on,omitempty"`
	// TakesOver says what an apply takes over, which needs Adopt: whose
	// the release is, when it is another's, and of a federation run the
	// resources that exist and no release owns ("resources no release
	// owns: <kind>/<namespace>/<name>, ...").
	TakesOver string `json:"takes_over,omitempty"`
	// Drift are the resources of the current revision that differ in the
	// cluster: a release whose digest is unchanged and that drifted is
	// planned as an upgrade, which applies it again.
	Drift []RiggerDriftEntry `json:"drift,omitempty"`
	// Held are the resources the current revision keeps held
	// ("<kind>/<namespace>/<name>: <reason>", "<kind>/<name>: <reason>" for
	// a kind of the whole cluster): a federation run held their removal or
	// their change, which stops work, and only a run with PruneGuarded makes
	// it.
	Held []string `json:"held,omitempty"`
	// Holding is set for an upgrade of the content of the current revision
	// that is planned only because that revision holds resources: an apply
	// of a federation run without PruneGuarded skips it when the plan
	// changes nothing but them.
	Holding bool `json:"holding,omitempty"`
}

// RiggerDriftEntry is a resource of a release that differs in the cluster.
type RiggerDriftEntry struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Detail says what differs, in the words of the server.
	Detail string `json:"detail"`
}

// RiggerStackPlan is the plan of a stack.
type RiggerStackPlan struct {
	Stack    string              `json:"stack"`
	Region   string              `json:"region"`
	Releases []RiggerReleasePlan `json:"releases"`
	// Generate are the values an apply generates; Secrets what it does to
	// the secrets of the stack.
	Generate []string         `json:"generate,omitempty"`
	Secrets  []map[string]any `json:"secrets,omitempty"`
	Outputs  []map[string]any `json:"outputs"`
}

// RiggerStackPlanResponse is the plan of a stack and its warnings.
type RiggerStackPlanResponse struct {
	Plan     *RiggerStackPlan
	Warnings []string
}

// RiggerRevision is the current revision of a release of a stack.
type RiggerRevision struct {
	Release RiggerReleaseRef `json:"release"`
	Number  uint64           `json:"number"`
	Module  RiggerModuleRef  `json:"module"`
	// Owner is the stack: <namespace>/<name>.
	Owner  string `json:"owner,omitempty"`
	Status string `json:"status"`
}

// RiggerDrift is what differs of a resource of a release.
type RiggerDrift struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Detail string `json:"detail"`
}

// RiggerReleaseStatus is a release a stack owns and its drift.
type RiggerReleaseStatus struct {
	Revision RiggerRevision `json:"revision"`
	Drift    []RiggerDrift  `json:"drift,omitempty"`
}

// RiggerStackStatus is the status of a stack.
type RiggerStackStatus struct {
	Stack    string
	Releases []RiggerReleaseStatus
}

// RiggerOperation is an apply or a destroy of a stack the servers run.
type RiggerOperation struct {
	Namespace string                `json:"namespace"`
	Name      string                `json:"name"`
	Spec      RiggerOperationSpec   `json:"spec"`
	Status    RiggerOperationStatus `json:"status"`
}

// RiggerOperationSpec is what an operation does.
type RiggerOperationSpec struct {
	Stack       string `json:"stack"`
	Action      string `json:"action"`
	Source      string `json:"source,omitempty"`
	Version     string `json:"version,omitempty"`
	FilesDigest string `json:"filesDigest,omitempty"`
	// Origin is where the sender of a local stack fetched it from.
	Origin      *RiggerStackOrigin `json:"origin,omitempty"`
	Prune       bool               `json:"prune,omitempty"`
	Adopt       bool               `json:"adopt,omitempty"`
	RequestedBy string             `json:"requestedBy,omitempty"`
	// Federation is set for a federation run.
	Federation bool `json:"federation,omitempty"`
	// PruneGuarded is set for a federation run that makes the deletions and
	// changes that stop work.
	PruneGuarded bool `json:"pruneGuarded,omitempty"`
	// FederationObject is the package object a federation run applies,
	// <epoch>.<version>-<digest>.
	FederationObject string `json:"federationObject,omitempty"`
}

// RiggerOperationStatus is how an operation went: Phase is Running,
// Succeeded, Failed, Cancelled or Interrupted.
type RiggerOperationStatus struct {
	Phase           string                   `json:"phase,omitempty"`
	Plan            []RiggerOperationRelease `json:"plan,omitempty"`
	Outcomes        []RiggerOperationRelease `json:"outcomes,omitempty"`
	Error           string                   `json:"error,omitempty"`
	StartedAt       string                   `json:"startedAt,omitempty"`
	FinishedAt      string                   `json:"finishedAt,omitempty"`
	LogSubject      string                   `json:"logSubject,omitempty"`
	LogStored       bool                     `json:"logStored,omitempty"`
	LogDropped      int64                    `json:"logDropped,omitempty"`
	CancelRequested bool                     `json:"cancelRequested,omitempty"`
}

// RiggerOperationRelease is a release of an operation.
type RiggerOperationRelease struct {
	Namespace string `json:"namespace"`
	Release   string `json:"release"`
	Action    string `json:"action"`
	Revision  uint64 `json:"revision,omitempty"`
	Skipped   bool   `json:"skipped,omitempty"`
	// Failed is set for the release the operation failed at.
	Failed bool `json:"failed,omitempty"`
	// Warnings are what the servers said of the release: of its plan in
	// the plan of the operation, of its apply in the outcomes.
	Warnings []string `json:"warnings,omitempty"`
	// Gate says which deployments of the release wait for an operator's
	// approval: its apply ended at their approval gate.
	Gate string `json:"gate,omitempty"`
	// Held is set for a release a federation run keeps, or in the plan will
	// keep, because it holds resources whose deletion or change stops work.
	Held bool `json:"held,omitempty"`
	// Holds are, in the outcomes, the resources the release holds after the
	// operation: "<kind>/<namespace>/<name>: <reason>" as its current
	// revision records them. The apply decides them, so they can differ
	// from what the plan showed as held.
	Holds []string `json:"holds,omitempty"`
}

// RiggerLogLine is a record of the log of an operation (time, level, msg
// and the attributes of the record) and its sequence.
type RiggerLogLine struct {
	Seq  uint64
	Line map[string]any
}

// RiggerOperationLog is a page of the log of an operation.
type RiggerOperationLog struct {
	Lines []RiggerLogLine
	// Phase is the phase of the operation; Finished reports that no records
	// will follow.
	Phase    string
	Finished bool
	// LogUnavailable says why this page has no records: the log could not
	// be read (a server without a bus), and Finished is of the phase alone.
	LogUnavailable string
}

// StackPlan plans a stack.
func (r *Rigger) StackPlan(req *RiggerStackRequest, w *WriteOptions) (*RiggerStackPlanResponse, *WriteMeta, error) {
	var out RiggerStackPlanResponse

	wm, err := r.client.put("/v1/rigger/stack/plan", req, &out, w)
	if err != nil {
		return nil, nil, err
	}

	return &out, wm, nil
}

// StackStatus reads the releases a stack owns, their revision and drift.
func (r *Rigger) StackStatus(req *RiggerStackRequest, w *WriteOptions) (*RiggerStackStatus, *WriteMeta, error) {
	var out RiggerStackStatus

	wm, err := r.client.put("/v1/rigger/stack/status", req, &out, w)
	if err != nil {
		return nil, nil, err
	}

	return &out, wm, nil
}

// StackApply starts the apply of a stack and returns its operation.
func (r *Rigger) StackApply(req *RiggerStackRequest, w *WriteOptions) (*RiggerOperation, *WriteMeta, error) {
	return r.stackOperation("apply", req, w)
}

// StackDestroy starts the uninstall of the releases of a stack and returns
// its operation.
func (r *Rigger) StackDestroy(req *RiggerStackRequest, w *WriteOptions) (*RiggerOperation, *WriteMeta, error) {
	return r.stackOperation("destroy", req, w)
}

func (r *Rigger) stackOperation(action string, req *RiggerStackRequest, w *WriteOptions) (*RiggerOperation, *WriteMeta, error) {
	var out RiggerOperation

	wm, err := r.client.put("/v1/rigger/stack/"+action, req, &out, w)
	if err != nil {
		return nil, nil, err
	}

	return &out, wm, nil
}

// Operation reads an operation in the namespace of the query options.
func (r *Rigger) Operation(name string, q *QueryOptions) (*RiggerOperation, *QueryMeta, error) {
	obj, qm, err := r.client.Objects().Get(RiggerObjectGroup, RiggerOperationKind, name, q)
	if err != nil {
		return nil, nil, err
	}

	op := &RiggerOperation{Namespace: obj.Namespace, Name: obj.Name}

	for _, part := range []struct {
		from map[string]any
		to   any
	}{{obj.Spec, &op.Spec}, {obj.Status, &op.Status}} {
		data, err := json.Marshal(part.from)
		if err != nil {
			return nil, nil, err
		}

		if err := json.Unmarshal(data, part.to); err != nil {
			return nil, nil, err
		}
	}

	return op, qm, nil
}

// CancelOperation stops an operation before its next release.
func (r *Rigger) CancelOperation(name string, w *WriteOptions) (*RiggerOperation, *WriteMeta, error) {
	var out RiggerOperation

	wm, err := r.client.put("/v1/rigger/operation/"+url.PathEscape(name)+"/cancel", nil, &out, w)
	if err != nil {
		return nil, nil, err
	}

	return &out, wm, nil
}

// OperationLog reads the records of the log of an operation after the
// sequence after, at most limit (0: 500), waiting up to wait for the first.
func (r *Rigger) OperationLog(name string, after uint64, limit int, wait time.Duration, q *QueryOptions) (*RiggerOperationLog, *QueryMeta, error) {
	v := url.Values{}
	if after > 0 {
		v.Set("after", strconv.FormatUint(after, 10))
	}

	if limit > 0 {
		v.Set("limit", strconv.Itoa(limit))
	}

	if wait > 0 {
		v.Set("wait", wait.String())
	}

	path := "/v1/rigger/operation/" + url.PathEscape(name) + "/log"
	if len(v) > 0 {
		path += "?" + v.Encode()
	}

	var out RiggerOperationLog

	qm, err := r.client.query(path, &out, q)
	if err != nil {
		return nil, nil, err
	}

	return &out, qm, nil
}
