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
// take (builtinReleaseResource), nor is a node pool the servers made for a
// client as they made it (bareNodePool), and a tenant's are the tenant's.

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
// refuses one the caller may not write anyway. So is one the release's
// interrupted operation made (interruptedAttempt).
//
// An object that belongs to another object (CustomObject.Owners: one a
// controller made) is refused, with a take-over too: the garbage collector
// deletes it with its owner, whatever release declares it.
func (m *releaseManager) unownedResources(snap *state.StateSnapshot, aclObj *acl.ACL, rel *structs.Release,
	resources []*structs.ReleaseResource, owners, tenants map[string]string) ([]*structs.ReleaseResourceRef, error) {

	attempt, err := interruptedAttempt(snap, rel)
	if err != nil {
		return nil, err
	}
	var out []*structs.ReleaseResourceRef
	var controlled []string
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
		if !live.exists() || attempt.made(key, live) || bareNodePool(live) {
			continue
		}
		if o := live.res.Object; o != nil && len(o.Owners) > 0 && o.Owners[0] != nil {
			controlled = append(controlled, fmt.Sprintf("%s %s belongs to object %s/%s; a release cannot take it over",
				o.KindRef(), o.Name, o.Owners[0].Kind, o.Owners[0].Name))
			continue
		}
		out = append(out, ref)
	}
	if len(controlled) > 0 {
		return nil, structs.NewReleaseConflictError("%s", strings.Join(controlled, "; "))
	}
	return out, nil
}

// bareNodePool reports a node pool as the servers make one for a client
// that registers in a pool that does not exist (UpsertNode): a name and
// nothing else. It holds nothing anyone wrote, so a release takes it without
// a take-over; one with a description, meta or a scheduler configuration
// is taken over only when asked to.
func bareNodePool(live *liveResource) bool {
	p := live.res.NodePool
	return p != nil && p.Description == "" && len(p.Meta) == 0 && p.SchedulerConfiguration == nil
}

// releaseAttempt is what the last operation of a release attempted when a
// leader change interrupted it: the keys of the resources of its revision,
// and the indexes the revision was created and last written at.
type releaseAttempt struct {
	keys     map[string]bool
	from, to uint64
}

// made reports whether the interrupted operation made the resource: it is
// one of its revision, created after the revision was written and no later
// than the revision was marked interrupted (failInterruptedRevision). One
// made by hand after that is no one's.
func (a *releaseAttempt) made(key string, live *liveResource) bool {
	return a != nil && a.keys[key] && live.createIndex > a.from && live.createIndex <= a.to
}

// interruptedAttempt returns what the last operation of rel attempted when
// a leader change interrupted it. Such an operation stops without recording
// what it made (failInterrupted), so the objects it made are the release's
// without a take-over. Nil when the last operation was not interrupted: one
// that failed restored or recorded what it made (finishFailed), and an
// object of its revision that exists now was made by someone else.
func interruptedAttempt(snap *state.StateSnapshot, rel *structs.Release) (*releaseAttempt, error) {
	if rel == nil || rel.Status == nil || rel.Status.LastOperation == nil {
		return nil, nil
	}
	last := rel.Status.LastOperation
	if last.Revision == 0 || last.Revision == rel.Status.Revision {
		return nil, nil
	}
	obj, err := snap.CustomObjectByName(nil, structs.ReleaseObjectGroup, structs.ReleaseRevisionKind,
		rel.Namespace, structs.ReleaseRevisionObjectName(rel.Name, last.Revision))
	if err != nil || obj == nil {
		return nil, err
	}
	rev, err := structs.ReleaseRevisionFromObject(obj)
	if err != nil {
		return nil, fmt.Errorf("revision %d of release %q: %w", last.Revision, rel.Name, err)
	}
	interrupted := last.Error == releaseInterruptedMessage ||
		rev.Status != nil && rev.Status.Message == releaseInterruptedMessage
	if !interrupted || rev.Spec == nil {
		return nil, nil
	}
	keys := map[string]bool{}
	for _, ref := range rev.Spec.Resources {
		if ref != nil && ref.Hook == "" {
			keys[ref.Key()] = true
		}
	}
	return &releaseAttempt{keys: keys, from: obj.CreateIndex, to: obj.ModifyIndex}, nil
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
