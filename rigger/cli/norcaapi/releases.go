// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/module"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// The description of a release is for people: its owner is the field Owner
// of the release API, and nothing is read from the description.
const (
	ownerPrefix = "rigger stack "
	ownDesc     = "rigger"
)

// ownerOf returns the stack that owns a release or a revision, as
// host.StackOwner.
func ownerOf(owner *api.ReleaseOwner) string {
	if owner == nil || owner.Kind != api.ReleaseOwnerKindStack {
		return ""
	}

	return host.StackOwner(owner.Namespace, owner.Name)
}

var errOwner = errors.New("the owner of a release is <namespace>/<stack>")

// Releases is the release API of Norca (host.Releases).
type Releases struct {
	client *api.Client
}

var _ host.Releases = (*Releases)(nil)

// NewReleases returns the release API of the cluster of client.
func NewReleases(client *api.Client) *Releases {
	return &Releases{client: client}
}

func query(ctx context.Context, namespace string) *api.QueryOptions {
	return (&api.QueryOptions{Namespace: namespace}).WithContext(ctx)
}

func write(ctx context.Context, namespace string) *api.WriteOptions {
	return (&api.WriteOptions{Namespace: namespace}).WithContext(ctx)
}

// notFound maps a 404 of the API onto host.ErrNotFound.
func notFound(err error) error {
	var resp api.UnexpectedResponseError
	if errors.As(err, &resp) && resp.StatusCode() == http.StatusNotFound {
		return fmt.Errorf("%w: %w", host.ErrNotFound, err)
	}

	return err
}

// Current returns the current revision of a release.
func (r *Releases) Current(ctx context.Context, ref host.ReleaseRef) (host.Revision, error) {
	rel, _, err := r.client.Releases().Info(ref.Name, query(ctx, ref.Namespace))
	if err != nil {
		return host.Revision{}, notFound(err)
	}

	if rel.Spec == nil || rel.Spec.Revision == 0 {
		return host.Revision{}, fmt.Errorf("%w: release %s/%s has no revision", host.ErrNotFound, ref.Namespace, ref.Name)
	}

	rev, _, err := r.client.Releases().Revision(ref.Name, rel.Spec.Revision, query(ctx, ref.Namespace))
	if err != nil {
		return host.Revision{}, notFound(err)
	}

	out := revision(ref, rev)
	if rel.Status != nil {
		out.Status = CurrentStatus(rel.Status.Phase, out.Status)
		out.Gate = GateState(rel.Status)
		out.Held = HeldOf(rel.Status)
	}

	return out, nil
}

// History returns the revisions of a release, newest first.
func (r *Releases) History(ctx context.Context, ref host.ReleaseRef) ([]host.Revision, error) {
	revs, _, err := r.client.Releases().History(ref.Name, query(ctx, ref.Namespace))
	if err != nil {
		return nil, notFound(err)
	}

	out := make([]host.Revision, 0, len(revs))
	for _, rev := range revs {
		out = append(out, revision(ref, rev))
	}

	slices.SortFunc(out, func(a, b host.Revision) int { return cmp.Compare(b.Number, a.Number) })

	return out, nil
}

// Owned returns the current revisions of the releases of every namespace
// the stack owns (ownerOf).
func (r *Releases) Owned(ctx context.Context, owner string) ([]host.Revision, error) {
	rels, _, err := r.client.Releases().List(query(ctx, "*"))
	if err != nil {
		return nil, err
	}

	return OwnedOf(rels, owner), nil
}

// OwnedOf returns the current revisions of the releases of the list that
// the stack owns.
func OwnedOf(rels []*api.Release, owner string) []host.Revision {
	var out []host.Revision

	for _, rel := range rels {
		if rel.Spec == nil || ownerOf(rel.Spec.Owner) != owner {
			continue
		}

		out = append(out, CurrentOf(rel))
	}

	return out
}

// CurrentStatus is the status of a current revision: deployed only when
// its release is too, which an uninstall that failed is not.
func CurrentStatus(releasePhase, revisionStatus string) string {
	if revisionStatus == host.StatusDeployed {
		return releasePhase
	}

	return revisionStatus
}

// foreignManager is the manager of a pack when that is not Rigger: a pack
// without one is the pack manager's.
func foreignManager(p *api.ReleasePack) string {
	if p == nil || p.Manager == api.ReleaseManagerRigger {
		return ""
	}

	return cmp.Or(p.Manager, api.ReleaseManagerPack)
}

// CurrentOf is the current revision of a release, as a list shows it: its
// number, module, owner and phase.
func CurrentOf(rel *api.Release) host.Revision {
	rev := host.Revision{Release: host.ReleaseRef{Namespace: rel.Namespace, Name: rel.Name}}

	if rel.Spec != nil {
		rev.Number, rev.Module = rel.Spec.Revision, moduleRef(rel.Spec.Pack)
		rev.ForeignManager = foreignManager(rel.Spec.Pack)
		rev.Owner = ownerOf(rel.Spec.Owner)
	}

	if rel.Status != nil {
		rev.Status = rel.Status.Phase
		rev.Held = HeldOf(rel.Status)
	}

	return rev
}

// HeldOf are the resources the status of a release marks held, as
// host.Revision.Held says them: "<kind>/<namespace>/<name>: <reason>", or
// "<kind>/<name>: <reason>" for one of no namespace.
func HeldOf(status *api.ReleaseStatus) []string {
	var out []string

	for _, ref := range status.Resources {
		if ref == nil || !ref.Held {
			continue
		}

		name := ref.Type + "/" + ref.Name
		if ref.Namespace != "" {
			name = ref.Type + "/" + ref.Namespace + "/" + ref.Name
		}

		out = append(out, name+": "+ref.HeldReason)
	}

	return out
}

// Plan returns what the server would change for the request.
func (r *Releases) Plan(ctx context.Context, req host.ApplyRequest) (host.Plan, error) {
	areq, err := applyRequest(req)
	if err != nil {
		return host.Plan{}, err
	}

	resp, _, err := r.client.Releases().Plan(req.Release.Name, areq, write(ctx, req.Release.Namespace))
	if err != nil {
		return host.Plan{}, err
	}

	return PlanOf(req.Release, resp), nil
}

// PlanOf is the plan of a release from the answer of a dry run: the
// resources it would change, each with its namespace, the release that
// owns it now when that is another, the reason the server would refuse it
// and the lines of a job's diff, whether no release owns it (of a
// federation run), whether a federation run holds it and why, and the
// warnings of the server. An unchanged resource is left out, unless the
// server would refuse it (an apply by this token would fail), or another
// release or none owns it (an apply takes it over, which needs adopt).
func PlanOf(ref host.ReleaseRef, resp *api.ReleaseApplyResponse) host.Plan {
	plan := host.Plan{Release: ref, Warnings: slices.Clone(resp.Warnings)}

	for _, ch := range resp.Changes {
		if ch == nil || ch.Action == "" || ch.Action == "unchanged" && ch.Error == "" && ch.Owner == "" && !ch.Unowned {
			continue
		}

		c := host.Change{
			Kind: resource.Kind(ch.Type), Namespace: ch.Namespace, Name: ch.Name, Action: host.Action(ch.Action),
			Owner: ch.Owner, Unowned: ch.Unowned, Error: ch.Error, Diff: jobDiffLines(ch.JobDiff),
			Held: ch.Held, HeldReason: ch.HeldReason,
		}

		// Only the right of the token is missing: no refusal (design 6.7).
		if ch.NotChecked != "" {
			c.Error, c.NotChecked = "", ch.NotChecked
		}

		plan.Changes = append(plan.Changes, c)
	}

	return plan
}

// Drift returns the resources of a release that differ in the cluster.
func (r *Releases) Drift(ctx context.Context, ref host.ReleaseRef) (host.Drift, error) {
	resp, _, err := r.client.Releases().Drift(ref.Name, write(ctx, ref.Namespace))
	if err != nil {
		return host.Drift{}, notFound(err)
	}

	return DriftOf(ref, resp), nil
}

// DriftOf is the drift of a release from the answer of the release API.
func DriftOf(ref host.ReleaseRef, resp *api.ReleaseDriftResponse) host.Drift {
	d := host.Drift{Release: ref}
	for _, e := range resp.Resources {
		d.Entries = append(d.Entries, host.DriftEntry{Kind: resource.Kind(e.Type), Name: e.Name, Detail: e.Reason})
	}

	return d
}

// Apply applies the request as a new revision.
func (r *Releases) Apply(ctx context.Context, req host.ApplyRequest) (host.Revision, error) {
	areq, err := applyRequest(req)
	if err != nil {
		return host.Revision{}, err
	}

	resp, _, err := r.client.Releases().Apply(req.Release.Name, areq, write(ctx, req.Release.Namespace))
	if err != nil {
		return host.Revision{}, err
	}

	rev := host.Revision{
		Release: req.Release, Number: resp.Revision, Module: req.Module, Digest: req.Digest, Owner: req.Owner,
		Warnings: slices.Clone(resp.Warnings),
	}

	if resp.Release != nil && resp.Release.Status != nil {
		rev.Status = resp.Release.Status.Phase
		rev.Gate = GateState(resp.Release.Status)
		rev.Held = HeldOf(resp.Release.Status)
	}

	return rev, nil
}

// GateState is the state of the approval gates a release operation ended
// at, from the Ready condition of the release (host.Revision.Gate): empty
// unless the condition has one of the reasons of a gate.
func GateState(status *api.ReleaseStatus) string {
	ready := status.Condition(api.ReleaseConditionReady)
	if ready == nil {
		return ""
	}

	switch ready.Reason {
	case api.ReleaseReadyAwaitingApproval:
		return "waits for approval: " + ready.Message
	case api.ReleaseReadyRejected:
		return "rejected: " + ready.Message
	case api.ReleaseReadyDeploymentFailed:
		return "deployment failed after the approval: " + ready.Message
	case api.ReleaseReadySuperseded:
		return "superseded, the version was replaced by a newer one: " + ready.Message
	default:
		return ""
	}
}

// Rollback makes an earlier revision current again, when that is of the
// same manager and owner.
func (r *Releases) Rollback(ctx context.Context, ref host.ReleaseRef, number uint64) (host.Revision, error) {
	return r.RollbackRevision(ctx, ref, number, false)
}

// RollbackRevision is Rollback; with adopt it restores a revision of
// another manager or owner too.
func (r *Releases) RollbackRevision(ctx context.Context, ref host.ReleaseRef, number uint64, adopt bool) (host.Revision, error) {
	req := &api.ReleaseRollbackRequest{Revision: number, Wait: true, Adopt: adopt}

	resp, _, err := r.client.Releases().Rollback(ref.Name, req, write(ctx, ref.Namespace))
	if err != nil {
		return host.Revision{}, notFound(err)
	}

	return r.revisionOf(ctx, ref, resp.Revision)
}

// Test runs the tests of the current revision of a release (its hook jobs
// of the phase test) and waits for them; timeout 0 is the servers'
// default. A failed test is a result with Succeeded false, not an error.
func (r *Releases) Test(ctx context.Context, ref host.ReleaseRef, timeout time.Duration) (*api.ReleaseTestResult, error) {
	resp, _, err := r.client.Releases().Test(ref.Name, timeout, write(ctx, ref.Namespace))
	if err != nil {
		return nil, notFound(err)
	}

	return resp, nil
}

// Uninstall removes a release and its resources.
func (r *Releases) Uninstall(ctx context.Context, ref host.ReleaseRef) error {
	_, _, err := r.client.Releases().Delete(ref.Name, &api.ReleaseDeleteOptions{Propagation: api.ReleasePropagationBackground}, write(ctx, ref.Namespace))

	return notFound(err)
}

func (r *Releases) revisionOf(ctx context.Context, ref host.ReleaseRef, number uint64) (host.Revision, error) {
	rev, _, err := r.client.Releases().Revision(ref.Name, number, query(ctx, ref.Namespace))
	if err != nil {
		return host.Revision{}, err
	}

	return revision(ref, rev), nil
}

// RevisionOf maps a revision of the release API.
func RevisionOf(ref host.ReleaseRef, rev *api.ReleaseRevision) host.Revision {
	return revision(ref, rev)
}

// revision maps a revision of the API.
func revision(ref host.ReleaseRef, rev *api.ReleaseRevision) host.Revision {
	out := host.Revision{Release: ref, Number: rev.Revision}

	if s := rev.Spec; s != nil {
		out.Module = moduleRef(s.Pack)
		out.ForeignManager = foreignManager(s.Pack)
		out.Digest = cmp.Or(s.InputDigest, s.ValuesHash)
		out.Owner = ownerOf(s.Owner)

		if t, err := time.Parse(time.RFC3339, s.CreateTime); err == nil {
			out.CreatedAt = t
		}
	}

	if rev.Status != nil {
		out.Status = rev.Status.Phase
	}

	return out
}

func moduleRef(p *api.ReleasePack) host.ModuleRef {
	if p == nil {
		return host.ModuleRef{}
	}

	ref := host.ModuleRef{Name: p.Name, Source: p.Source, Version: p.Version, Ref: p.Ref, Commit: p.Commit, Digest: p.Digest}
	if p.TrustedSigner != "" {
		ref.Signers = []string{p.TrustedSigner}
	}

	// The stored signatures go with the module: a request made from a
	// revision that was read carries them as the one that applied it did.
	for _, s := range p.Signatures {
		if s != nil {
			ref.Signatures = append(ref.Signatures, host.Signature{Payload: s.Payload, Signature: s.Signature})
		}
	}

	return ref
}

// ApplyRequest maps a request of the engine onto a request of the release
// API (applyRequest).
func ApplyRequest(req host.ApplyRequest) (*api.ReleaseApplyRequest, error) {
	return applyRequest(req)
}

// applyRequest maps a request of the engine onto the release API: the
// module in the pack fields with the manager rigger, the digest of the
// release in InputDigest, the stack in Owner (step 4.4 of norca's
// design/rig-integration.md), Adopt, TakeOwnership, Federation and
// PruneGuarded as they are.
func applyRequest(req host.ApplyRequest) (*api.ReleaseApplyRequest, error) {
	out := &api.ReleaseApplyRequest{
		Pack: &api.ReleasePack{
			Name: req.Module.Name, Version: req.Module.Version, Source: req.Module.Source, Ref: req.Module.Ref, Digest: req.Module.Digest,
			Commit:     req.Module.Commit,
			Requires:   requires(req.Module.Requires),
			Signatures: signatures(req.Module.Signatures),
			Manager:    api.ReleaseManagerRigger,
		},
		Description: ownDesc,
		Values:      req.Values,
		InputDigest: req.Digest,
		Atomic:      req.Settings.Atomic,
		Wait:        req.Settings.Wait,
		Timeout:     req.Settings.Timeout,
		MaxHistory:  req.Settings.MaxHistory,
		// The engine asks for each where the plan showed it (review of
		// fix/rigger-review-2026-12-01, item B7).
		Adopt:         req.Adopt,
		TakeOwnership: req.TakeOwnership,
		Federation:    req.Federation,
		PruneGuarded:  req.PruneGuarded,
	}

	if req.Owner != "" {
		namespace, name, ok := strings.Cut(req.Owner, "/")
		if !ok || namespace == "" || name == "" {
			return nil, fmt.Errorf("%w: %q", errOwner, req.Owner)
		}

		out.Description = ownerPrefix + req.Owner
		out.Owner = &api.ReleaseOwner{Kind: api.ReleaseOwnerKindStack, Namespace: namespace, Name: name}
	}

	for _, r := range req.Resources {
		rr, secrets, err := releaseResource(r, req.Release.Namespace, req.Secrets[host.SecretsKey(r.Kind, r.Name)])
		if err != nil {
			return nil, err
		}

		out.Resources = append(out.Resources, rr)

		if secrets.variable != nil {
			out.Secrets = append(out.Secrets, secrets.variable)
		}

		if secrets.authMethod != nil {
			out.AuthMethodSecrets = append(out.AuthMethodSecrets, secrets.authMethod)
		}

		if secrets.volume != nil {
			out.VolumeSecrets = append(out.VolumeSecrets, secrets.volume)
		}
	}

	return out, nil
}

func signatures(sigs []host.Signature) []*api.ReleasePackSignature {
	out := make([]*api.ReleasePackSignature, 0, len(sigs))
	for _, s := range sigs {
		out = append(out, &api.ReleasePackSignature{Payload: s.Payload, Signature: s.Signature})
	}

	return out
}

func requires(r *module.Requires) *api.ReleasePackRequires {
	if r == nil {
		return &api.ReleasePackRequires{Features: []string{}}
	}

	features := r.Features
	if features == nil {
		features = []string{}
	}

	return &api.ReleasePackRequires{Norca: r.Norca, Features: features}
}

// List returns the current revisions of the releases of a namespace, "*"
// for every namespace.
func (r *Releases) List(ctx context.Context, namespace string) ([]host.Revision, error) {
	rels, _, err := r.client.Releases().List(query(ctx, namespace))
	if err != nil {
		return nil, err
	}

	out := make([]host.Revision, 0, len(rels))

	for _, rel := range rels {
		out = append(out, CurrentOf(rel))
	}

	slices.SortFunc(out, func(a, b host.Revision) int {
		return strings.Compare(a.Release.Namespace+"/"+a.Release.Name, b.Release.Namespace+"/"+b.Release.Name)
	})

	return out, nil
}
