// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A release that no longer has a namespace deletes it. Secrets are no resources of
// a release, so nothing but the request can say that they may go with it
// (PurgeSecrets): an operation without that looks for them before it changes
// anything. The deletion itself is refused too, for a secret written meanwhile.

// planDeletions returns the changes of the deletion of refs, and says which
// secrets would go with the namespaces among them.
func (op *releaseOp) planDeletions(snap *state.StateSnapshot, aclObj *acl.ACL, action string,
	refs []*structs.ReleaseResourceRef) ([]*structs.ReleaseResourceChange, error) {

	changes := make([]*structs.ReleaseResourceChange, 0, len(refs))
	for _, ref := range refs {
		change := &structs.ReleaseResourceChange{
			Type: ref.Type, Namespace: ref.Namespace, Name: ref.Name, Action: structs.ReleaseChangeDelete,
		}
		changes = append(changes, change)
		switch {
		case isReleaseOperatorConfig(ref.Type):
			op.operatorConfigLeaves(ref)
		case ref.Type != structs.ReleaseResourceNamespace:
		case !aclObj.IsManagement():
			// Who may not delete the namespace is not told what is in it.
			change.Error = structs.ErrPermissionDenied.Error()
			change.NotChecked = notWritable(ref)
		default:
			contents, err := op.secretsOfNamespace(snap, ref)
			if err != nil {
				return nil, err
			}
			if !contents.HasSecrets() {
				continue
			}
			change.Purge = contents.SecretsString()
			if contents.SecretLeases > 0 {
				change.Purge += fmt.Sprintf("; %d lease(s) are not revoked and keep the namespace until they are", contents.SecretLeases)
			}
			if !op.purgeSecrets {
				change.Error = "its secrets would be deleted with it: " + purgeHint(action)
			}
		}
	}
	return changes, nil
}

// checkPurge refuses an operation that would delete secrets with a namespace among
// refs when its request does not agree to it. A caller who may not delete a
// namespace gets the answer of the deletion instead.
func (op *releaseOp) checkPurge(snap *state.StateSnapshot, aclObj *acl.ACL, action string, refs []*structs.ReleaseResourceRef) error {
	if op.purgeSecrets || !aclObj.IsManagement() {
		return nil
	}
	var found []string
	for _, ref := range refs {
		if ref.Type != structs.ReleaseResourceNamespace {
			continue
		}
		contents, err := op.secretsOfNamespace(snap, ref)
		if err != nil {
			return err
		}
		if contents.HasSecrets() {
			found = append(found, fmt.Sprintf("%s (%s)", ref, contents.SecretsString()))
		}
	}
	if len(found) == 0 {
		return nil
	}
	return structs.NewErrRPCCodedf(http.StatusConflict,
		"the %s of the release %q would delete the secrets of %s with it, and nothing was changed: %s",
		action, op.name, strings.Join(found, ", "), purgeHint(action))
}

// secretsOfNamespace counts what is in the namespace ref when the operation would
// delete it, and nothing when it would leave it alone (stillReleases).
func (op *releaseOp) secretsOfNamespace(snap *state.StateSnapshot, ref *structs.ReleaseResourceRef) (*structs.NamespaceContents, error) {
	live, err := op.m.readLive(snap, ref)
	if err != nil {
		return nil, err
	}
	if !live.exists() {
		return &structs.NamespaceContents{Namespace: ref.Name}, nil
	}
	why, err := op.notReleases(snap, ref, live)
	if err != nil {
		return nil, err
	}
	if why != "" {
		return &structs.NamespaceContents{Namespace: ref.Name}, nil
	}
	return snap.NamespaceContents(nil, ref.Name)
}

// purgeHint says how the secrets can be deleted by an operation of the action.
func purgeHint(action string) string {
	if action == structs.ReleaseActionRollback {
		return "a rollback never deletes secrets, delete them before it, " +
			"or the namespace with \"norca namespace delete -purge-secrets\""
	}
	return "it is done only when asked to (PurgeSecrets of the request; the flag --purge-secrets)"
}

// warnPurged says in the release which secrets went with the namespace ref: no
// later revision and no restore brings them back.
func (op *releaseOp) warnPurged(ref *structs.ReleaseResourceRef, contents *structs.NamespaceContents) {
	if contents.HasSecrets() {
		op.warn("%s was deleted with its secrets (%s): neither a rollback nor a restore brings them back", ref, contents.SecretsString())
	}
}
