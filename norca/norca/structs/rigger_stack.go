// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import "slices"

// The record of a stack of Rigger: what the servers applied last of it. A
// client that runs many stacks (the GitOps of the deployer) asks the servers
// which of them changed since (Rigger.StackCheck) and sends only those.

// RiggerStackRecord is the record of a stack of Rigger (a namespace and a
// stack name): the last apply of it, written with the end of that apply in
// one Raft apply. The destroy of the stack deletes it.
type RiggerStackRecord struct {
	Namespace string
	Stack     string

	// Succeeded reports that the last apply succeeded in full: every release
	// of the stack installed, upgraded or unchanged, none failed, skipped or
	// stopped at an approval gate, and the apply was not cancelled. A record
	// that is not is written when an apply starts and when one ends
	// otherwise; then the other fields but Operation are empty.
	Succeeded bool

	// PackageDigest is the digest of the package of the stack that was
	// applied (rigger.Package.Digest); empty for a published stack, which
	// the servers fetched themselves.
	PackageDigest string

	// ValuesHash is the hash of the values of the apply (the api module's
	// RiggerValuesHash).
	ValuesHash string

	// EvaluationDigest is the digest of what the servers add to the
	// evaluation of a stack themselves: the version of their Rigger, their
	// region and the settings the evaluation reads.
	EvaluationDigest string

	// Releases are the releases the stack owned after the apply, with the
	// revision each had then.
	Releases []RiggerStackRelease

	// Secrets are the secrets of the stack after the apply: those it
	// creates or overwrites, with their modify index then, and those of its
	// generated values (Generated), whose existence alone counts.
	Secrets []RiggerStackSecret

	// Operation is the operation that wrote the record.
	Operation string

	CreateIndex uint64
	ModifyIndex uint64
}

// RiggerStackRelease names a release of a stack, with the number of its
// newest revision (ReleaseSpec.Revision) after the apply: a rollback or a
// write of the release by another changes it.
type RiggerStackRelease struct {
	Namespace string
	Name      string
	Revision  uint64
}

// RiggerStackSecret is a secret of a stack in the secret store, with its
// modify index after the apply. Generated marks the secret of the generated
// values of the stack: an apply writes into it only the values missing, so
// an edit of it changes nothing an apply would, and only its deletion
// counts (the apply would generate the values again).
type RiggerStackSecret struct {
	Namespace   string
	Path        string
	ModifyIndex uint64
	Generated   bool
}

// Copy returns a copy of the record.
func (r *RiggerStackRecord) Copy() *RiggerStackRecord {
	if r == nil {
		return nil
	}

	c := *r
	c.Releases = slices.Clone(r.Releases)
	c.Secrets = slices.Clone(r.Secrets)

	return &c
}

// RiggerOperationWriteRequest is the Raft request of a write of an operation
// of Rigger (rigger.norca.io/Operation) together with the record of its
// stack: the start and the end of an apply or a destroy. Object is written
// as CustomObjectUpsertStateRequest writes it, with its check-and-set on
// ExpectedModifyIndex; nil leaves the operations as they are. Record is the
// record of the stack as it is after the write, or with DeleteRecord the
// stack (Namespace, Stack) whose record is deleted; nil leaves the records
// as they are. A conflict of the check-and-set writes neither.
//
// RecordAtEnd marks the change of the record by the end of its operation
// (Record.Operation), which is made only while the record is none or that
// operation's: the end of an older operation, written late or by the
// operator that marks it interrupted, leaves the record of a newer one as
// it is. The start of an operation changes the record whatever it is.
type RiggerOperationWriteRequest struct {
	Object              *CustomObject
	ExpectedModifyIndex uint64

	Record       *RiggerStackRecord
	DeleteRecord bool
	RecordAtEnd  bool

	WriteRequest
}

// The event stream topic of the records of the stacks of Rigger.
const (
	// TopicRiggerStack is the event stream topic of the records of the
	// stacks: an event is in the namespace of its stack, its key is the
	// name of the stack, and a token sees it with read on the releases of
	// the namespace (what a plan of the stack needs).
	TopicRiggerStack Topic = "RiggerStack"

	// TypeRiggerStackRecorded: the record of a stack is written (an apply
	// starts or ends).
	TypeRiggerStackRecorded = "RiggerStackRecorded"

	// TypeRiggerStackRecordDeleted: the record of a stack is deleted (a
	// destroy of the stack, the deletion of its namespace).
	TypeRiggerStackRecordDeleted = "RiggerStackRecordDeleted"
)

// RiggerStackEvent is the payload of the events of the RiggerStack topic:
// the record as it is written, or as it was when it is deleted, as a token
// that sees the event may see it (RiggerStackEventRecord).
type RiggerStackEvent struct {
	Record *RiggerStackEventRecord
}

// RiggerStackEventRecord is a record of a stack as its events show it to a
// token that may read the releases of its namespace. It holds only the
// releases and secrets in that namespace (that of the stack): the token may
// not read the others. It leaves out the hash of the values, which hold
// resolved secrets and is compared only in the servers, and the modify
// indexes of the secrets, which tell a token that may not read a secret
// when it was written.
type RiggerStackEventRecord struct {
	Namespace        string
	Stack            string
	Succeeded        bool
	PackageDigest    string
	EvaluationDigest string
	Releases         []RiggerStackRelease
	Secrets          []RiggerStackEventSecret
	Operation        string
	CreateIndex      uint64
	ModifyIndex      uint64
}

// RiggerStackEventSecret is a secret of a stack as its events show it:
// without its modify index.
type RiggerStackEventSecret struct {
	Namespace string
	Path      string
	Generated bool
}
