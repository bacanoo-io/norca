// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// An object that exists and that no release owns (made by hand, with the
// CLI apply commands, or left behind by an uninstall that orphaned it) is
// taken over by a release only when asked to (TakeOwnership; adopt of a
// Rigger run), as one of another release: a release never makes a hand-made
// object its own unseen. The objects Norca makes itself are no one's to
// take (builtinReleaseResource), and a tenant's are the tenant's.

// norcaSystemNamespace is the namespace of the cluster's own services. The
// deployer makes it without a release, before any release can.
const norcaSystemNamespace = "norca-system"

// builtinReleaseResource reports whether Norca made the resource itself, so
// that a release declares it without taking it over:
//   - the namespace default and the namespace norca-system;
//   - the node pools all and default (a release can't own them; that is
//     refused before, ReleaseResource.Validate);
//   - the scheduler and the autopilot configuration, which always exist;
//   - the object kinds of the servers (the release kinds and the built-in
//     ones; a write of them is refused by the object endpoint).
func builtinReleaseResource(ref *structs.ReleaseResourceRef) bool {
	switch ref.Type {
	case structs.ReleaseResourceNamespace:
		return ref.Name == structs.DefaultNamespace || ref.Name == norcaSystemNamespace
	case structs.ReleaseResourceNodePool:
		return ref.Name == structs.NodePoolAll || ref.Name == structs.NodePoolDefault
	case structs.ReleaseResourceSchedulerConfig, structs.ReleaseResourceAutopilotConfig:
		return true
	case structs.ReleaseResourceObjectKind:
		group, kind, err := structs.ParseObjectKindRef(ref.Name)
		return err == nil && (isReleaseObjectKind(group, kind) || isManagedObjectKind(group, kind))
	}
	return false
}

// unownedResources returns the resources of an operation that exist and
// that no release (this one included) and no tenant owns, and that Norca
// did not make itself. owners and tenants are the owners in the state of
// snap (releaseOwners, tenantOwners).
//
// A resource the caller may not both read and write is left out: whether it
// exists is not told to a caller who may not read it (PK-3), and an apply
// refuses one the caller may not write anyway. So is one the operation's
// own interrupted attempt made (attemptedResources).
func (m *releaseManager) unownedResources(snap *state.StateSnapshot, aclObj *acl.ACL, rel *structs.Release,
	resources []*structs.ReleaseResource, owners, tenants map[string]string) ([]*structs.ReleaseResourceRef, error) {

	attempted, since, err := attemptedResources(snap, rel)
	if err != nil {
		return nil, err
	}
	var out []*structs.ReleaseResourceRef
	for _, res := range resources {
		if res.IsHook() {
			continue
		}
		ref := res.Ref()
		key := ref.Key()
		if _, owned := owners[key]; owned {
			continue
		}
		if _, owned := tenants[key]; owned {
			continue
		}
		if builtinReleaseResource(ref) || !allowReleaseResourceRead(aclObj, res) || !allowReleaseResourceApply(aclObj, res) {
			continue
		}
		live, err := m.readLive(snap, ref)
		if err != nil {
			return nil, err
		}
		if !live.exists() || attempted[key] && live.createIndex > since {
			continue
		}
		out = append(out, ref)
	}
	return out, nil
}

// attemptedResources returns the keys of the resources of the revision the
// last operation of rel attempted and did not deploy, and the index at which
// that revision was written. An operation interrupted by a leader change
// stops without recording what it made (failInterrupted): an object of the
// revision made after the revision was written is that operation's, and so
// the release's. None for a new release and for one whose last operation
// deployed its revision.
func attemptedResources(snap *state.StateSnapshot, rel *structs.Release) (map[string]bool, uint64, error) {
	if rel == nil || rel.Spec == nil || rel.Status == nil || rel.Spec.Revision == 0 || rel.Spec.Revision == rel.Status.Revision {
		return nil, 0, nil
	}
	obj, err := snap.CustomObjectByName(nil, structs.ReleaseObjectGroup, structs.ReleaseRevisionKind,
		rel.Namespace, structs.ReleaseRevisionObjectName(rel.Name, rel.Spec.Revision))
	if err != nil || obj == nil {
		return nil, 0, err
	}
	rev, err := structs.ReleaseRevisionFromObject(obj)
	if err != nil || rev.Spec == nil {
		return nil, 0, nil
	}
	keys := map[string]bool{}
	for _, ref := range rev.Spec.Resources {
		if ref != nil && ref.Hook == "" {
			keys[ref.Key()] = true
		}
	}
	return keys, obj.CreateIndex, nil
}

// unownedName is how the refusal of a take-over names a resource: "acl
// policy reader", "job web in namespace shop".
func unownedName(ref *structs.ReleaseResourceRef) string {
	name := strings.ReplaceAll(ref.Type, "-", " ") + " " + ref.Name
	if ref.Namespace != "" {
		name += " in namespace " + ref.Namespace
	}
	return name
}

// unownedConflict is the refusal of an operation that would take over the
// resources no release owns without being asked to.
func unownedConflict(refs []*structs.ReleaseResourceRef) error {
	parts := make([]string, 0, len(refs)+1)
	for _, ref := range refs {
		parts = append(parts, unownedName(ref)+" exists and no release owns it")
	}
	if len(refs) == 1 {
		parts = append(parts, "give --adopt to take it over")
	} else {
		parts = append(parts, "give --adopt to take them over")
	}
	return structs.NewReleaseConflictError("%s", strings.Join(parts, "; "))
}

// planOwners are the owners a plan shows for the resources it takes over:
// the release of each one taken from another release, ReleaseOwnerNone for
// each one no release owns.
func planOwners(taken map[string]string, unowned []*structs.ReleaseResourceRef) map[string]string {
	out := maps.Clone(taken)
	if out == nil {
		out = map[string]string{}
	}
	for _, ref := range unowned {
		out[ref.Key()] = structs.ReleaseOwnerNone
	}
	return out
}

// recordAdoption records on the release the event of the resources its
// operation took over, from other releases (taken) and from no release
// (unowned): the reason Adopted, the resources in the message and their keys
// in the meta "resources". Nothing when it took none over.
func (m *releaseManager) recordAdoption(op *releaseOp, taken map[string]string, unowned []*structs.ReleaseResourceRef) {
	if len(taken) == 0 && len(unowned) == 0 {
		return
	}
	var said, keys []string
	for _, ref := range unowned {
		said = append(said, ref.String()+", which no release owned")
		keys = append(keys, ref.Key())
	}
	for _, key := range slices.Sorted(maps.Keys(taken)) {
		said = append(said, fmt.Sprintf("%s of release %q", key, taken[key]))
		keys = append(keys, key)
	}
	m.recordEvent(op.namespace, op.name, structs.ObjectEventTypeNormal, "Adopted",
		"took over "+strings.Join(said, "; "), map[string]string{"resources": strings.Join(keys, ",")})
}
