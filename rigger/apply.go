// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/oplog"
	"github.com/bacanoo-io/norca/rigger/sign"
)

// ApplyOptions are the options of an apply.
type ApplyOptions struct {
	// Prune uninstalls the releases the stack owns and no longer has
	// (design 9.3); without it they are only shown.
	Prune bool
	// Adopt takes over the releases the plan shows as taken over
	// (ReleasePlan.TakesOver): those another package manager applied or
	// another stack owns, and the resources of a release that the plan shows
	// as another release's (host.Change.Owner), as after a release renamed
	// in a stack (host.ApplyRequest.Adopt), or as no release's
	// (host.Unowned), as an object made by hand. A release whose plan shows
	// none of these is applied without it.
	Adopt bool
	// PurgeSecrets deletes the secrets the plan shows as going with a
	// namespace (host.Change.Purge). A plan that shows none is applied
	// without it.
	PurgeSecrets bool
}

// DestroyOptions are the options of a destroy.
type DestroyOptions struct {
	// PurgeSecrets deletes the secrets of the namespaces the releases of the
	// stack made with them; without it a destroy that would do so removes
	// nothing (ErrPurgeNeeded).
	PurgeSecrets bool
}

// ReleaseOutcome is what an apply did to a release.
type ReleaseOutcome struct {
	Release  host.ReleaseRef `json:"release"`
	Action   ReleaseAction   `json:"action"`
	Revision uint64          `json:"revision,omitempty"`
	// Skipped is set for a remove without prune and for the releases after
	// a failure.
	Skipped bool `json:"skipped,omitempty"`
	// Failed is set for the release whose apply failed: the apply stopped
	// there, and the error of the apply says why.
	Failed bool `json:"failed,omitempty"`
	// Warnings are what the server said of the apply of the release.
	Warnings []string `json:"warnings,omitempty"`
	// Gate says which deployments of the release wait for an operator's
	// approval: the apply ended at their approval gate (host.Revision.Gate).
	Gate string `json:"gate,omitempty"`
}

// ErrGeneratedMeanwhile is the error of an apply whose generated values
// were written by another run after the plan.
var ErrGeneratedMeanwhile = errors.New("the generated values of the stack were written by another run since the plan; plan again")

// ErrRefused is the error of an apply of a plan in which the servers would
// refuse a change (StackPlan.Refused): nothing of it is applied.
var ErrRefused = errors.New("the servers would refuse a change of the plan")

// CheckRefused returns ErrRefused with the first change the servers would
// refuse and why, or nil for a plan they would not refuse.
func (p *StackPlan) CheckRefused() error {
	for _, rp := range p.Releases {
		for _, c := range rp.Changes {
			if c.Error != "" {
				return fmt.Errorf("release %s/%s, %s %s: %s: %w", rp.Release.Namespace, rp.Release.Name, c.Kind, c.Name, c.Error, ErrRefused)
			}
		}
	}

	return nil
}

// ErrAdoptNeeded is the error of an apply that would take over a release,
// or a resource of another release or of no release, and was not asked to.
var ErrAdoptNeeded = errors.New("it is taken over only when asked to (adopt; the flag --adopt)")

// CheckAdopt returns the error of an apply of the plan without Adopt
// (ApplyOptions): ErrAdoptNeeded with the release when it takes one over.
func (p *StackPlan) CheckAdopt(adopt bool) error {
	for i := range p.Releases {
		if err := p.Releases[i].checkAdopt(adopt); err != nil {
			return err
		}
	}

	return nil
}

// ErrPurgeNeeded is the error of an apply or a destroy that would delete the
// secrets of a namespace with it, and was not asked to.
var ErrPurgeNeeded = errors.New("they are deleted only when asked to (purge secrets; the flag --purge-secrets)")

// CheckPurge returns the error of an apply of the plan with the options:
// ErrPurgeNeeded with the namespaces when it would delete secrets with them
// and PurgeSecrets does not ask for it. A release that stays without Prune
// deletes none.
func (p *StackPlan) CheckPurge(opts ApplyOptions) error {
	var purged []string

	for i := range p.Releases {
		if rp := &p.Releases[i]; rp.Action != ActionRemove || opts.Prune {
			purged = append(purged, purgedNamespaces(rp.Release, rp.Changes)...)
		}
	}

	return checkPurge(purged, opts.PurgeSecrets)
}

// purgedNamespaces are the namespaces whose secrets go with them by the changes
// of a release, as "release <release>, namespace <name> (<counts>)".
func purgedNamespaces(ref host.ReleaseRef, changes []host.Change) []string {
	var out []string

	for _, c := range changes {
		if c.Purge != "" {
			out = append(out, fmt.Sprintf("release %s/%s, namespace %s (%s)", ref.Namespace, ref.Name, c.Name, c.Purge))
		}
	}

	return out
}

func checkPurge(purged []string, purgeSecrets bool) error {
	if purgeSecrets || len(purged) == 0 {
		return nil
	}

	return fmt.Errorf("the secrets of these namespaces would be deleted with them: %s: %w", strings.Join(purged, "; "), ErrPurgeNeeded)
}

func (rp *ReleasePlan) checkAdopt(adopt bool) error {
	switch {
	case adopt:
		return nil
	case rp.TakesOver != "":
		return fmt.Errorf("release %s/%s belongs to %s: %w", rp.Release.Namespace, rp.Release.Name, rp.TakesOver, ErrAdoptNeeded)
	}

	if taken := rp.takenResources(); len(taken) > 0 {
		return fmt.Errorf("release %s/%s takes over %s: %w", rp.Release.Namespace, rp.Release.Name, strings.Join(taken, ", "), ErrAdoptNeeded)
	}

	return nil
}

// takenResources are the resources of the plan another release owns, as
// "<kind> <name> of release <owner>", and those that exist and no release
// owns (host.Unowned), as "<kind> <name>, which exists and no release owns":
// an apply takes them over (Adopt).
func (rp *ReleasePlan) takenResources() []string {
	var out []string

	for _, c := range rp.Changes {
		switch c.Owner {
		case "":
		case host.Unowned:
			out = append(out, fmt.Sprintf("%s %s, which exists and no release owns", c.Kind, c.Name))
		default:
			out = append(out, fmt.Sprintf("%s %s of release %s", c.Kind, c.Name, c.Owner))
		}
	}

	return out
}

// ApplyStack applies a plan (design 9.2): the generated values and the
// secrets first, created once, then the releases in the order of their
// dependencies, each waiting until it is ready, and with prune the removals.
// A plan the servers would refuse a change of (StackPlan.Refused) is not
// applied: ErrRefused before anything is written. The first failure stops
// the rest; a second apply goes on where it stopped, because its plan skips
// what is done.
func (e *Engine) ApplyStack(ctx context.Context, plan *StackPlan, opts ApplyOptions) (_ []ReleaseOutcome, retDiags hcl.Diagnostics) {
	defer e.recoverDiags(ctx, "stack.apply", &retDiags)

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "stack.apply", "stack", plan.Stack, "region", plan.Region)

	out, err := e.applyStack(ctx, plan, opts)
	span.End(ctx, err)

	if err != nil {
		return out, errorDiags("Apply stopped", err)
	}

	return out, nil
}

func (e *Engine) applyStack(ctx context.Context, plan *StackPlan, opts ApplyOptions) ([]ReleaseOutcome, error) {
	if e.releases == nil || e.secrets == nil {
		return nil, ErrNoCluster
	}

	// Before anything is written: the servers would refuse a change of a
	// refused plan, after the releases before it are applied (review of
	// fix/rigger-review-2026-12-01, item B4).
	if err := plan.CheckRefused(); err != nil {
		return nil, err
	}

	if err := plan.CheckAdopt(opts.Adopt); err != nil {
		return nil, err
	}

	if err := plan.CheckPurge(opts); err != nil {
		return nil, err
	}

	if err := e.applyGenerated(ctx, plan); err != nil {
		return nil, err
	}

	if err := e.applySecrets(ctx, plan); err != nil {
		return nil, err
	}

	outcomes := make([]ReleaseOutcome, 0, len(plan.Releases))

	for i, rp := range plan.Releases {
		// A cancel stops the apply between two releases: the release being
		// applied finishes, the rest are skipped.
		if err := ctx.Err(); err != nil {
			for _, rest := range plan.Releases[i:] {
				outcomes = append(outcomes, ReleaseOutcome{Release: rest.Release, Action: rest.Action, Skipped: true})
			}

			return outcomes, fmt.Errorf("stopped before release %s/%s: %w", rp.Release.Namespace, rp.Release.Name, err)
		}

		outcome, err := e.applyRelease(ctx, rp, opts)
		outcome.Failed = err != nil
		outcomes = append(outcomes, outcome)

		if err != nil {
			for _, rest := range plan.Releases[i+1:] {
				outcomes = append(outcomes, ReleaseOutcome{Release: rest.Release, Action: rest.Action, Skipped: true})
			}

			return outcomes, fmt.Errorf("release %s/%s: %w", rp.Release.Namespace, rp.Release.Name, err)
		}
	}

	return outcomes, nil
}

const (
	// defaultReleaseWait is how long the servers wait for a release whose
	// settings name no timeout (structs.DefaultReleaseTimeout of Norca).
	defaultReleaseWait = 5 * time.Minute
	// releaseWriteGrace is how much longer than the wait of the servers the
	// engine waits for the answer to the write of a release.
	releaseWriteGrace = time.Minute
)

// writeContext is the context of the write of one release (an apply, an
// uninstall). A cancel of the apply does not cut it: the release being
// applied finishes and a cancel takes effect before the next (design 9.2).
// It ends when the servers' wait of the release (wait, else their default)
// is over by releaseWriteGrace.
func writeContext(ctx context.Context, wait time.Duration) (context.Context, context.CancelFunc) {
	if wait <= 0 {
		wait = defaultReleaseWait
	}

	return context.WithTimeout(context.WithoutCancel(ctx), wait+releaseWriteGrace)
}

// uninstalled is the error of the uninstall of a release by a prune or a
// destroy: none for a release that is gone already, which another run (or a
// person) uninstalled since it was read. The plan binds nothing: the servers
// do not check that a release is still the revision the plan saw (an open
// point of the global state work, STATUS.md).
func uninstalled(err error) error {
	if errors.Is(err, host.ErrNotFound) {
		return nil
	}

	return err
}

// applyRelease applies the plan of one release.
func (e *Engine) applyRelease(ctx context.Context, rp ReleasePlan, opts ApplyOptions) (ReleaseOutcome, error) {
	outcome := ReleaseOutcome{Release: rp.Release, Action: rp.Action, Revision: rp.Revision}

	switch rp.Action {
	case ActionInstall, ActionUpgrade:
		ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "release.apply",
			"release", rp.Release.Name, "namespace", rp.Release.Namespace, "action", string(rp.Action))

		// Adopt is for a release the plan showed as taken over, and
		// TakeOwnership for the resources it showed as taken from other
		// releases. One that became another's since the plan is refused by
		// the server, as without adopt: it is not taken over unseen.
		req := rp.request
		req.Adopt = opts.Adopt && rp.TakesOver != ""
		req.TakeOwnership = opts.Adopt && len(rp.takenResources()) > 0
		// So for the secrets that go with a namespace.
		req.PurgeSecrets = opts.PurgeSecrets && len(purgedNamespaces(rp.Release, rp.Changes)) > 0

		writeCtx, cancel := writeContext(ctx, req.Settings.Timeout)
		rev, err := e.releases.Apply(writeCtx, req)

		cancel()
		span.End(ctx, err)

		if err != nil {
			return outcome, err
		}

		outcome.Revision, outcome.Warnings = rev.Number, rev.Warnings
		outcome.Gate = rev.Gate
	case ActionRemove:
		if !opts.Prune {
			outcome.Skipped = true

			return outcome, nil
		}

		ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "release.prune", "release", rp.Release.Name, "namespace", rp.Release.Namespace)
		writeCtx, cancel := writeContext(ctx, 0)
		err := uninstalled(e.releases.Uninstall(writeCtx, rp.Release, host.UninstallOptions{
			PurgeSecrets: opts.PurgeSecrets && len(purgedNamespaces(rp.Release, rp.Changes)) > 0,
		}))

		cancel()
		span.End(ctx, err)

		if err != nil {
			return outcome, err
		}
	case ActionUnchanged, ActionDisabled:
	}

	return outcome, nil
}

// applyGenerated writes the values the plan generated, and those it carries
// over into the namespace of their part, into the secret of the generated
// values of each namespace they live in, keeping those already there.
func (e *Engine) applyGenerated(ctx context.Context, plan *StackPlan) error {
	byNamespace := map[string][]string{}

	for _, name := range slices.Concat(plan.Generate, plan.carry) {
		ns := cmp.Or(plan.generatedIn[name], plan.namespace)
		byNamespace[ns] = append(byNamespace[ns], name)
	}

	for _, ns := range slices.Sorted(maps.Keys(byNamespace)) {
		if err := e.writeGenerated(ctx, plan, ns, byNamespace[ns]); err != nil {
			return fmt.Errorf("namespace %s: %w", ns, err)
		}
	}

	return nil
}

// writeGenerated writes the values of names the plan generated or carries
// over into the secret of the generated values of a namespace: a check and
// set on the values it read, so that of two runs only one stores its
// values. A value carried over that another run stored already is no
// conflict.
func (e *Engine) writeGenerated(ctx context.Context, plan *StackPlan, namespace string, names []string) error {
	existing, err := e.readGenerated(ctx, plan.namespace, plan.Stack, namespace)
	if err != nil {
		return err
	}

	items, read := map[string]host.Sensitive{}, map[string]host.Sensitive{}
	for k, v := range existing {
		items[k], read[k] = host.NewSensitive(v), host.NewSensitive(v)
	}

	written := 0

	for _, name := range names {
		if v, ok := existing[name]; ok {
			if slices.Contains(plan.carry, name) && v == plan.generated[name] {
				continue
			}

			return ErrGeneratedMeanwhile
		}

		items[name] = host.NewSensitive(plan.generated[name])
		written++
	}

	if written == 0 {
		return nil
	}

	secret := host.Secret{
		Namespace: namespace, Path: generatedPath(plan.namespace, plan.Stack, namespace), Items: items, Owner: plan.owner(),
	}
	if len(existing) > 0 {
		secret.Overwrite, secret.Replaces = true, read
	}

	stored, err := e.secrets.Ensure(ctx, secret)
	if err != nil {
		return err
	}

	// The values of this plan are stored, or none of it is applied.
	if !stored {
		return ErrGeneratedMeanwhile
	}

	return nil
}

// applySecrets creates the secrets of the stack, owned by it, or overwrites
// those that say so and whose items the plan found to differ. A secret the
// plan keeps is only created again when it is gone since: its items are not
// written as a new version. One the plan creates is created only, so that
// the stack is recorded as its owner (host.Secret.Owner); one made meanwhile
// by another is left as it is.
func (e *Engine) applySecrets(ctx context.Context, plan *StackPlan) error {
	for i, s := range plan.secrets {
		items := make(map[string]host.Sensitive, len(s.Items))
		for _, k := range slices.Sorted(maps.Keys(s.Items)) {
			items[k] = host.NewSensitive(s.Items[k])
		}

		action := secretOverwrite
		if i < len(plan.Secrets) {
			action = plan.Secrets[i].Action
		}

		secret := host.Secret{
			Namespace: s.Namespace, Path: s.Path, Items: items, Overwrite: s.Overwrite && action == secretOverwrite, Owner: plan.owner(),
		}
		if _, err := e.secrets.Ensure(ctx, secret); err != nil {
			return fmt.Errorf("secret %s/%s: %w", s.Namespace, s.Path, err)
		}
	}

	return nil
}

// ReleaseStatus is the state of a release a stack owns.
type ReleaseStatus struct {
	Revision host.Revision     `json:"revision"`
	Drift    []host.DriftEntry `json:"drift,omitempty"`
}

// StackStatus returns the releases a stack owns, their current revision
// and their drift (design 9.3).
func (e *Engine) StackStatus(ctx context.Context, s *Stack) (_ []ReleaseStatus, retErr error) {
	defer e.recoverErr(ctx, "stack.status", &retErr)

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "stack.status", "stack", s.Name())

	out, err := e.stackStatus(ctx, host.StackOwner(s.Namespace(), s.Name()))
	span.End(ctx, err)

	return out, err
}

func (e *Engine) stackStatus(ctx context.Context, owner string) ([]ReleaseStatus, error) {
	if e.releases == nil {
		return nil, ErrNoCluster
	}

	owned, err := e.releases.Owned(ctx, owner)
	if err != nil {
		return nil, err
	}

	out := make([]ReleaseStatus, 0, len(owned))

	for _, rev := range owned {
		current, err := e.releases.Current(ctx, rev.Release)

		// A record without its current revision, as an uninstall or an
		// apply interrupted between its two writes leaves it, is shown as
		// the list has it, with no drift read: the status of the stack,
		// and a destroy of it, which removes the record, do not fail on it.
		if errors.Is(err, host.ErrNotFound) {
			out = append(out, ReleaseStatus{Revision: rev})

			continue
		}

		if err != nil {
			return nil, err
		}

		drift, err := e.releases.Drift(ctx, rev.Release)
		if err != nil {
			return nil, err
		}

		out = append(out, ReleaseStatus{Revision: current, Drift: drift.Entries})
	}

	return out, nil
}

// CheckDestroy returns the error of a destroy of the stack with the options:
// ErrPurgeNeeded with the namespaces when it would delete secrets with them
// and PurgeSecrets does not ask for it.
func (e *Engine) CheckDestroy(ctx context.Context, s *Stack, opts DestroyOptions) (retErr error) {
	defer e.recoverErr(ctx, "stack.destroy", &retErr)

	if e.releases == nil {
		return ErrNoCluster
	}

	owned, err := e.releases.Owned(ctx, host.StackOwner(s.Namespace(), s.Name()))
	if err != nil {
		return err
	}

	return e.checkDestroy(ctx, owned, opts)
}

func (e *Engine) checkDestroy(ctx context.Context, owned []host.Revision, opts DestroyOptions) error {
	if opts.PurgeSecrets {
		return nil
	}

	var purged []string

	for _, rev := range owned {
		changes, err := e.planUninstall(ctx, rev.Release)
		if err != nil {
			return fmt.Errorf("release %s/%s: %w", rev.Release.Namespace, rev.Release.Name, err)
		}

		purged = append(purged, purgedNamespaces(rev.Release, changes)...)
	}

	return checkPurge(purged, false)
}

// planUninstall are the changes of the uninstall of a release; none for one
// that is gone already (uninstalled).
func (e *Engine) planUninstall(ctx context.Context, ref host.ReleaseRef) ([]host.Change, error) {
	plan, err := e.releases.PlanUninstall(ctx, ref)

	return plan.Changes, uninstalled(err)
}

// DestroyStack uninstalls the releases a stack owns, the releases that
// others depend on last. It keeps the secrets and the generated values: a
// later apply finds them again. Those in a namespace that a release of the
// stack made go with it, which is done only when asked to
// (DestroyOptions.PurgeSecrets): else nothing is uninstalled (CheckDestroy).
func (e *Engine) DestroyStack(ctx context.Context, s *Stack, opts DestroyOptions) (_ []host.ReleaseRef, retErr error) {
	defer e.recoverErr(ctx, "stack.destroy", &retErr)

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "stack.destroy", "stack", s.Name())

	out, err := e.destroyStack(ctx, s, opts)
	span.End(ctx, err)

	return out, err
}

func (e *Engine) destroyStack(ctx context.Context, s *Stack, opts DestroyOptions) ([]host.ReleaseRef, error) {
	if e.releases == nil {
		return nil, ErrNoCluster
	}

	owned, err := e.releases.Owned(ctx, host.StackOwner(s.Namespace(), s.Name()))
	if err != nil {
		return nil, err
	}

	if err := e.checkDestroy(ctx, owned, opts); err != nil {
		return nil, err
	}

	// The order of an apply, reversed: a release is removed before those it
	// reads. Releases no longer in the stack go first.
	order, diags := eval.StackReleaseOrder(s.s)
	if diags.HasErrors() {
		return nil, diags
	}

	rank := map[string]int{}
	for i, name := range order {
		rank[name] = i + 1
	}

	gone := len(order) + 1

	slices.SortStableFunc(owned, func(a, b host.Revision) int {
		return cmp.Or(rank[b.Release.Name], gone) - cmp.Or(rank[a.Release.Name], gone)
	})

	var removed []host.ReleaseRef

	for _, rev := range owned {
		// A cancel stops between two releases, as for an apply.
		if err := ctx.Err(); err != nil {
			return removed, fmt.Errorf("stopped before release %s/%s: %w", rev.Release.Namespace, rev.Release.Name, err)
		}

		ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "release.uninstall", "release", rev.Release.Name, "namespace", rev.Release.Namespace)
		writeCtx, cancel := writeContext(ctx, 0)
		err := uninstalled(e.releases.Uninstall(writeCtx, rev.Release, host.UninstallOptions{PurgeSecrets: opts.PurgeSecrets}))

		cancel()
		span.End(ctx, err)

		if err != nil {
			return removed, fmt.Errorf("release %s/%s: %w", rev.Release.Namespace, rev.Release.Name, err)
		}

		removed = append(removed, rev.Release)
	}

	return removed, nil
}

// PlanInstall plans one release of a module on its own (rigger install): a
// stack of one, owned by no stack.
func (e *Engine) PlanInstall(ctx context.Context, m *Module, in Install, set host.Settings) (_ *ReleasePlan, retDiags hcl.Diagnostics) {
	defer e.recoverDiags(ctx, "release.plan", &retDiags)

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "release.plan", "release", in.Release, "namespace", in.Namespace)

	rp, diags := e.planInstall(ctx, m, in, set)
	span.End(ctx, diagsErr(diags))

	return rp, diags
}

func (e *Engine) planInstall(ctx context.Context, m *Module, in Install, set host.Settings) (*ReleasePlan, hcl.Diagnostics) {
	if e.releases == nil {
		return nil, errorDiags("No cluster", ErrNoCluster)
	}

	if diags := checkInstall(in); diags.HasErrors() {
		return nil, diags
	}

	md := m.mod.Metadata
	facts := eval.Facts{Release: in.Release, Namespace: in.Namespace, Region: in.Region, ModuleName: md.Name, ModuleVersion: md.Version}

	regional, diags := moduleValues(m, in.Region, in.Values)
	if diags.HasErrors() {
		return nil, diags
	}

	vars, res, moreDiags := e.evaluateModule(ctx, m, regional, facts)
	if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
		return nil, diags
	}

	ref := host.ReleaseRef{Namespace: in.Namespace, Name: in.Release}

	moreDiags = e.checkServices(ctx, []*serviceRelease{{ref: ref, module: m.mod, result: res, inputs: vars}}, nil)
	diags = append(diags, moreDiags...)

	if moreDiags.HasErrors() {
		return nil, diags
	}

	alone := []requirer{{ref: ref, module: md, source: in.Source, vars: vars}}
	if moreDiags := e.checkRequires(ctx, alone, []host.ReleaseRef{ref}); moreDiags.HasErrors() {
		return nil, append(diags, moreDiags...)
	}

	o, err := installOrigin(m, in)
	if err != nil {
		return nil, append(diags, errorDiags("Signatures not read", err)...)
	}

	values := eval.MarkSensitive(m.mod, eval.TypedValues(valuesObject(in.Values), vars))

	rp, err := e.planRelease(ctx, ref, "", in.Region, o, values, res, set)
	if err != nil {
		return nil, append(diags, errorDiags("Release not compared", err)...)
	}

	rp.nextSteps = nextSteps(res.Outputs)

	return &rp, diags
}

// installOrigin is what the release of an install records of its module: the
// source, tag, signers and signatures of a fetched module; for a module
// loaded from files, the source of the install (else its directory) and
// the signatures in its directory, for the admission of the server
// (design 8.2).
func installOrigin(m *Module, in Install) (moduleOrigin, error) {
	if m.origin != nil {
		return *m.origin, nil
	}

	o := moduleOrigin{module: m.mod, source: m.mod.Dir}
	if in.Source != "" {
		o.source = in.Source
	}

	sigs, err := sign.ReadSignatures(m.fsys, ".")
	if err != nil {
		return moduleOrigin{}, err
	}

	for _, s := range sigs {
		o.signatures = append(o.signatures, host.Signature{Payload: s.Payload, Signature: s.Signature})
	}

	return o, nil
}

// ApplyInstall applies the plan of one release; of the options only Adopt
// and PurgeSecrets apply.
func (e *Engine) ApplyInstall(ctx context.Context, rp *ReleasePlan, opts ApplyOptions) (_ ReleaseOutcome, retErr error) {
	defer e.recoverErr(ctx, "release.apply", &retErr)

	if e.releases == nil {
		return ReleaseOutcome{}, ErrNoCluster
	}

	if err := rp.checkAdopt(opts.Adopt); err != nil {
		return ReleaseOutcome{}, err
	}

	if err := checkPurge(purgedNamespaces(rp.Release, rp.Changes), opts.PurgeSecrets); err != nil {
		return ReleaseOutcome{}, err
	}

	return e.applyRelease(ctx, *rp, ApplyOptions{Adopt: opts.Adopt, PurgeSecrets: opts.PurgeSecrets})
}
