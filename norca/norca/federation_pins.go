// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"fmt"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// riggerFederationPins pins the package object this region last applied: the
// FederationObject of the newest successful apply of the stack federation in
// norca-system (isSucceededFederationApply), newest by the create index of
// the operation. A plan, a destroy, and an apply that failed, was cancelled,
// was interrupted or still runs pin nothing. When the newest successful apply
// names no object, nothing is pinned. The heal of drift applies that object
// again, so the pruning keeps it, and the retention of operations keeps that
// operation (riggerOperationOperator.keepLast).
type riggerFederationPins struct{ srv *Server }

// isSucceededFederationApply reports whether an operation is a successful
// apply of the stack federation in norca-system: the operations the pins
// choose from.
func isSucceededFederationApply(op *RiggerOperation) bool {
	return op.Namespace == federationStackNamespace && op.Spec.Stack == federationStackName &&
		op.Spec.Action == riggerOperationApply && op.Status.Phase == riggerOpSucceeded
}

// PinnedFederationObjects returns at most one name, read from the state of
// this server.
func (p riggerFederationPins) PinnedFederationObjects(context.Context) ([]string, error) {
	iter, err := p.srv.State().CustomObjects(nil, structs.RiggerObjectGroup, structs.RiggerOperationKind,
		federationStackNamespace, state.SortDefault)
	if err != nil {
		return nil, fmt.Errorf("listing the operations of the stack %s: %w", federationStackName, err)
	}

	var (
		newest      *RiggerOperation
		newestIndex uint64
	)

	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		obj := raw.(*structs.CustomObject)
		if newest != nil && obj.CreateIndex <= newestIndex {
			continue
		}

		// The servers write operations against the schema of their kind; one
		// that does not decode is passed over, as the operator of operations
		// does. The namespace is checked too: the lookup is by prefix.
		op, err := riggerOperationFromObject(obj)
		if err != nil || !isSucceededFederationApply(op) {
			continue
		}

		newest, newestIndex = op, obj.CreateIndex
	}

	if newest == nil || newest.Spec.FederationObject == "" {
		return nil, nil
	}

	return []string{newest.Spec.FederationObject}, nil
}
