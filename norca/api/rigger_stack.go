// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strconv"
	"time"
)

// RiggerOperationKind is the kind of an operation of Rigger on a stack.
const RiggerOperationKind = "Operation"

// RiggerStackRequest names a stack and what to do with it: a published stack
// (Source: <namespace>/<name> of the global registry, or a git address;
// Version: a constraint), or a stack sent as a package (Files: the archive
// of rigger Engine.Package, with every source the stack uses). The
// namespace of the write options is the namespace of the stack. An error
// with diagnostics is a *RiggerError.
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
	// PurgeSecrets deletes the secrets and the secret engines of the
	// namespaces that the releases delete with them (RiggerChange.Purge). An
	// apply or a destroy that would do so without it starts nothing.
	PurgeSecrets bool `json:",omitempty"`
	// Origin is where the files of the stack came from; only with Files.
	Origin *RiggerStackOrigin `json:",omitempty"`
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
	Release  RiggerReleaseRef `json:"release"`
	Action   string           `json:"action"`
	Module   RiggerModuleRef  `json:"module"`
	Digest   string           `json:"digest,omitempty"`
	Revision uint64           `json:"revision,omitempty"`
	Changes  []RiggerChange   `json:"changes,omitempty"`
	// Warnings are what the servers said of the release.
	Warnings  []string `json:"warnings,omitempty"`
	DependsOn []string `json:"depends_on,omitempty"`
	// TakesOver says whose the release is when an apply takes it over,
	// which needs Adopt.
	TakesOver string `json:"takes_over,omitempty"`
	// Drift are the resources of the current revision that differ in the
	// cluster: a release whose digest is unchanged and that drifted is
	// planned as an upgrade, which applies it again.
	Drift []RiggerDriftEntry `json:"drift,omitempty"`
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
	Stack  string `json:"stack"`
	Region string `json:"region"`
	// RegionFile is the file of the values of the stack in its region the
	// plan took, regions/<region>.vars.hcl; empty when it has none.
	RegionFile string              `json:"region_file,omitempty"`
	Releases   []RiggerReleasePlan `json:"releases"`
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
	// Digest covers the module, the values and the settings of the revision.
	Digest string `json:"digest"`
	// Owner is the stack: <namespace>/<name>.
	Owner string `json:"owner,omitempty"`
	// ForeignManager is the package manager that applied the revision when
	// that is not Rigger.
	ForeignManager string `json:"foreign_manager,omitempty"`
	Status         string `json:"status"`
	// CreatedAt is when the servers made the revision.
	CreatedAt time.Time `json:"created_at"`
	// Warnings are what the servers said of the apply that made the
	// revision; none for a revision that was read.
	Warnings []string `json:"warnings,omitempty"`
	// Gate says which deployments of the revision wait for an operator's
	// approval, or were rejected or failed after it; empty when none.
	Gate string `json:"gate,omitempty"`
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
	Origin *RiggerStackOrigin `json:"origin,omitempty"`
	Prune  bool               `json:"prune,omitempty"`
	Adopt  bool               `json:"adopt,omitempty"`
	// PurgeSecrets reports that the request agreed to the deletion of the
	// secrets of the namespaces the operation deletes.
	PurgeSecrets bool   `json:"purgeSecrets,omitempty"`
	RequestedBy  string `json:"requestedBy,omitempty"`
	// Sources are the modules and parts of the stack as the servers checked
	// them when they loaded its package.
	Sources []RiggerCheckedSource `json:"sources,omitempty"`
}

// RiggerCheckedSource is a module or a part of a stack as the servers
// checked it: Kind is registry, published, git, oci or local; Source the
// address of the block without credentials; Signed is set when a trusted
// key signed it.
type RiggerCheckedSource struct {
	Release string `json:"release"`
	Part    string `json:"part,omitempty"`
	Kind    string `json:"kind"`
	Source  string `json:"source"`
	Version string `json:"version,omitempty"`
	Signed  bool   `json:"signed"`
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

	wm, err := r.client.put("/v1/rigger/stack/plan", req, &out, riggerWriteOptions(w))
	if err != nil {
		return nil, nil, riggerError(err)
	}

	return &out, wm, nil
}

// StackStatus reads the releases a stack owns, their revision and drift.
func (r *Rigger) StackStatus(req *RiggerStackRequest, w *WriteOptions) (*RiggerStackStatus, *WriteMeta, error) {
	var out RiggerStackStatus

	wm, err := r.client.put("/v1/rigger/stack/status", req, &out, riggerWriteOptions(w))
	if err != nil {
		return nil, nil, riggerError(err)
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

	wm, err := r.client.put("/v1/rigger/stack/"+action, req, &out, riggerWriteOptions(w))
	if err != nil {
		return nil, nil, riggerError(err)
	}

	return &out, wm, nil
}

// RiggerStackCheck asks the servers whether a stack changed since they
// applied it last: its namespace (empty: that of the write options), its
// name, the digest of its package (rigger.Package.Digest) and the hash of
// its values (RiggerValuesHash).
type RiggerStackCheck struct {
	Namespace     string
	Stack         string
	PackageDigest string
	ValuesHash    string
}

// RiggerStackCheckResult is the answer of the servers for a stack:
// RiggerCheckUnchanged, or RiggerCheckSend with the reason (one of the
// RiggerCheckReason values). A send without a reason is the answer for a
// stack the token may not apply (write on the releases of its namespace,
// as a stack apply needs): it tells nothing of the stack, and the apply
// that follows fails for the permission. A token that may only read the
// releases gets it too, so that the answers do not let it guess the values
// of a stack.
type RiggerStackCheckResult struct {
	Namespace string
	Stack     string
	Answer    string
	// Reason says why a stack is to be sent: new, package, values,
	// servers, failed or missing (the RiggerCheckReason values). failed is
	// also the reason for a stack whose last apply skipped a release to
	// remove because it ran without prune: it is sent until an apply with
	// prune removes the release.
	Reason string
}

// The answers of a check of a stack.
const (
	// RiggerCheckUnchanged: the last apply of the stack succeeded in full,
	// with this package and these values, on servers that evaluate it as
	// they did then, and every release it installed is still its own. An
	// apply of the stack would render the same releases as the last apply;
	// drift of the objects of a release is not considered.
	RiggerCheckUnchanged = "unchanged"
	// RiggerCheckSend: the stack is to be sent (applied).
	RiggerCheckSend = "send"
)

// The reasons of RiggerCheckSend.
const (
	// RiggerCheckReasonNew: the servers have no record of the stack: never
	// applied, destroyed, or the record is lost.
	RiggerCheckReasonNew = "new"
	// RiggerCheckReasonPackage: the package differs from the one applied.
	RiggerCheckReasonPackage = "package"
	// RiggerCheckReasonValues: the values differ from those applied.
	RiggerCheckReasonValues = "values"
	// RiggerCheckReasonServers: the servers evaluate stacks otherwise
	// since: another version of Rigger, or a setting the evaluation reads.
	RiggerCheckReasonServers = "servers"
	// RiggerCheckReasonFailed: the last apply did not succeed in full, or
	// is still running. An apply without prune that skipped a release to
	// remove did not do all it planned, so it is failed too: safe, as an
	// apply with prune afterwards removes the release and records the stack.
	RiggerCheckReasonFailed = "failed"
	// RiggerCheckReasonMissing: something the last apply put in place is
	// not as it left it: a release of the stack is gone, is another's, or
	// has another revision (a rollback, a write by another); a secret of
	// the stack is gone or was written since; the secret of its generated
	// values is gone. What the token may not read counts as unchanged.
	RiggerCheckReasonMissing = "missing"
)

// RiggerStackCheckMax is the most stacks one check holds; a run of more
// sends several.
const RiggerStackCheckMax = 1000

// riggerStackCheckRequest and riggerStackCheckResponse are the body and the
// answer of /v1/rigger/stack/check.
type riggerStackCheckRequest struct {
	Stacks []RiggerStackCheck
}

type riggerStackCheckResponse struct {
	Results []RiggerStackCheckResult
}

// StackCheck asks the servers which of the stacks changed since their last
// apply, in one request of at most RiggerStackCheckMax stacks. The results
// are in the order of the stacks. The servers render nothing for it.
func (r *Rigger) StackCheck(stacks []RiggerStackCheck, w *WriteOptions) ([]RiggerStackCheckResult, error) {
	var out riggerStackCheckResponse

	if _, err := r.client.post("/v1/rigger/stack/check", &riggerStackCheckRequest{Stacks: stacks}, &out, w); err != nil {
		return nil, err
	}

	return out.Results, nil
}

// RiggerValuesHash is the hash of the values of a stack request as the
// servers record it with an apply and compare it in a check: "sha256:" and
// the hexadecimal SHA-256 of the values file (values, HCL), or when it is
// empty of valuesJSON compacted; of nothing without values. A check sends
// the hash of the values its apply would send, in the same form.
func RiggerValuesHash(values string, valuesJSON json.RawMessage) string {
	var data []byte

	switch {
	case values != "":
		data = append([]byte("hcl\n"), values...)
	case len(valuesJSON) > 0:
		var buf bytes.Buffer
		if err := json.Compact(&buf, valuesJSON); err != nil {
			// Not JSON: the servers refuse the values of the apply anyway.
			buf.Reset()
			buf.Write(valuesJSON)
		}

		data = append([]byte("json\n"), buf.Bytes()...)
	}

	sum := sha256.Sum256(data)

	return "sha256:" + hex.EncodeToString(sum[:])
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
