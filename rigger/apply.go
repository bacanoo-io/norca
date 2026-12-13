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
	// in a stack (host.ApplyRequest.Adopt), or as owned by no release
	// (host.Change.Unowned). A release whose plan shows none of them is
	// applied without it.
	Adopt bool
	// Federation applies the releases as the configuration package of a
	// federation (host.ApplyRequest.Federation). It is set on the requests
	// of the apply only: the plan, whose dry runs take no options, shows
	// the resources owned by no release (host.Change.Unowned) only when
	// the host marks its dry runs as of a federation run itself, as the
	// Norca servers do for a federation stack run.
	Federation bool
	// PruneGuarded lets a federation run remove the resources whose
	// removal stops work (host.ApplyRequest.PruneGuarded).
	PruneGuarded bool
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
	// Held is set for a release a federation run keeps because it holds
	// resources whose removal or change stops work (host.Change.Held): a
	// release to remove that is not uninstalled but kept with only those,
	// and a release whose apply would change nothing but them, which is
	// not applied again.
	Held bool `json:"held,omitempty"`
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

// ErrAdoptNeeded is the error of an apply that would take over a release
// and was not asked to.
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

func (rp *ReleasePlan) checkAdopt(adopt bool) error {
	switch {
	case adopt:
		return nil
	case rp.takenFrom != "":
		return fmt.Errorf("release %s/%s belongs to %s: %w", rp.Release.Namespace, rp.Release.Name, rp.takenFrom, ErrAdoptNeeded)
	}

	if taken := rp.takenResources(); len(taken) > 0 {
		return fmt.Errorf("release %s/%s takes over %s: %w", rp.Release.Namespace, rp.Release.Name, strings.Join(taken, ", "), ErrAdoptNeeded)
	}

	if unowned := rp.unownedResources(); len(unowned) > 0 {
		return fmt.Errorf("release %s/%s takes over resources no release owns: %s: %w",
			rp.Release.Namespace, rp.Release.Name, strings.Join(unowned, ", "), ErrAdoptNeeded)
	}

	return nil
}

// takenResources are the resources of the plan another release owns, as
// "<kind> <name> of release <owner>": an apply takes them over (Adopt).
func (rp *ReleasePlan) takenResources() []string {
	var out []string

	for _, c := range rp.Changes {
		if c.Owner != "" {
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

	var err error

	switch rp.Action {
	case ActionInstall, ActionUpgrade:
		err = e.installRelease(ctx, rp, opts, &outcome)
	case ActionRemove:
		err = e.pruneRelease(ctx, rp, opts, &outcome)
	case ActionUnchanged, ActionDisabled:
	}

	return outcome, err
}

// installRelease applies the plan of a release to install or upgrade and
// records the revision in outcome.
func (e *Engine) installRelease(ctx context.Context, rp ReleasePlan, opts ApplyOptions, outcome *ReleaseOutcome) error {
	// An upgrade planned only because the release holds resources is not
	// made while it would change nothing but them, for the reasons it holds
	// them.
	if rp.Holding && opts.Federation && !opts.PruneGuarded && onlyHeldAs(rp.Changes, rp.Held) {
		outcome.Held = true

		return nil
	}

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "release.apply",
		"release", rp.Release.Name, "namespace", rp.Release.Namespace, "action", string(rp.Action))

	// Adopt is for a release the plan showed as taken over, and
	// TakeOwnership for the resources it showed as taken from other
	// releases or as owned by none. One that became another's since the
	// plan is refused by the server, as without adopt: it is not taken over
	// unseen.
	req := rp.request
	req.Adopt = opts.Adopt && rp.takenFrom != ""
	req.TakeOwnership = opts.Adopt && (len(rp.takenResources()) > 0 || len(rp.unownedResources()) > 0)
	req.Federation = opts.Federation
	req.PruneGuarded = opts.Federation && opts.PruneGuarded

	writeCtx, cancel := writeContext(ctx, req.Settings.Timeout)
	rev, err := e.releases.Apply(writeCtx, req)

	cancel()
	span.End(ctx, err)

	if err != nil {
		return err
	}

	outcome.Revision, outcome.Warnings = rev.Number, rev.Warnings
	outcome.Gate = rev.Gate
	outcome.Held = len(rev.Held) > 0

	return nil
}

// pruneRelease uninstalls a release the plan removes, when the run prunes;
// a federation run without PruneGuarded may keep it, holding what it holds
// (holdRemoved). outcome records what was done.
func (e *Engine) pruneRelease(ctx context.Context, rp ReleasePlan, opts ApplyOptions, outcome *ReleaseOutcome) error {
	if !opts.Prune {
		outcome.Skipped = true

		return nil
	}

	if opts.Federation && !opts.PruneGuarded {
		held, err := e.holdRemoved(ctx, rp, outcome)
		if err != nil || held {
			return err
		}
	}

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "release.prune", "release", rp.Release.Name, "namespace", rp.Release.Namespace)
	writeCtx, cancel := writeContext(ctx, 0)
	err := uninstalled(e.releases.Uninstall(writeCtx, rp.Release))

	cancel()
	span.End(ctx, err)

	return err
}

// holdRemoved keeps a release that a federation run without PruneGuarded
// removes while it holds resources whose removal stops work: the servers
// plan the release without resources, and when they hold the removal of
// some, the release is not uninstalled but applied so, which removes the
// rest and keeps only those, marked held. A release that already holds
// only them is not applied again. It reports false for a release whose
// plan holds nothing, which is uninstalled as before.
func (e *Engine) holdRemoved(ctx context.Context, rp ReleasePlan, outcome *ReleaseOutcome) (bool, error) {
	plan, err := e.removalPlan(ctx, rp)
	if err != nil || !slices.ContainsFunc(plan.Changes, func(c host.Change) bool { return c.Held }) {
		return false, err
	}

	outcome.Held = true
	if onlyHeldAs(plan.Changes, rp.Held) {
		return true, nil
	}

	req := rp.request
	req.Federation = true

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "release.hold", "release", rp.Release.Name, "namespace", rp.Release.Namespace)
	writeCtx, cancel := writeContext(ctx, 0)
	rev, err := e.releases.Apply(writeCtx, req)

	cancel()
	span.End(ctx, err)

	if err != nil {
		return true, err
	}

	outcome.Revision, outcome.Warnings = rev.Number, rev.Warnings

	return true, nil
}

// removalPlan is the servers' plan of a release a federation run removes:
// the release without resources, as holdRemoved applies it. Its held
// changes are what the run keeps; a release gone meanwhile has none.
func (e *Engine) removalPlan(ctx context.Context, rp ReleasePlan) (host.Plan, error) {
	req := rp.request
	req.Federation = true

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "release.plan_hold", "release", rp.Release.Name, "namespace", rp.Release.Namespace)
	plan, err := e.releases.Plan(ctx, req)

	span.End(ctx, err)

	if errors.Is(err, host.ErrNotFound) {
		return host.Plan{Release: rp.Release}, nil
	}

	return plan, err
}

// PlanHeldRemovals adds to a plan of a federation run without
// PruneGuarded what its apply holds of the releases it removes: the servers'
// plan of each without resources, as the apply decides (holdRemoved). A
// release whose plan holds something gets its changes, the held ones
// marked, and is kept by the apply; one whose plan holds nothing stays a
// plain remove. A plan of any other run needs none of it.
func (e *Engine) PlanHeldRemovals(ctx context.Context, plan *StackPlan) error {
	for i := range plan.Releases {
		rp := &plan.Releases[i]
		if rp.Action != ActionRemove {
			continue
		}

		p, err := e.removalPlan(ctx, *rp)
		if err != nil {
			return fmt.Errorf("release %s: %w", rp.Release.Name, err)
		}

		if slices.ContainsFunc(p.Changes, func(c host.Change) bool { return c.Held }) {
			rp.Changes, rp.Warnings = p.Changes, p.Warnings
		}
	}

	return nil
}

// onlyHeldAs reports whether changes are some, all of them held
// (host.Change.Held), and as held holds them: the same resources for the
// same reasons ("<kind>/<namespace>/<name>: <reason>", host.Revision.Held).
func onlyHeldAs(changes []host.Change, held []string) bool {
	if len(changes) == 0 || len(changes) != len(held) {
		return false
	}

	got := make([]string, 0, len(changes))

	for _, c := range changes {
		if !c.Held {
			return false
		}

		name := string(c.Kind) + "/" + c.Name
		if c.Namespace != "" {
			name = string(c.Kind) + "/" + c.Namespace + "/" + c.Name
		}

		got = append(got, name+": "+c.HeldReason)
	}

	want := slices.Clone(held)

	slices.Sort(got)
	slices.Sort(want)

	return slices.Equal(got, want)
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

// DestroyStack uninstalls the releases a stack owns, the releases that
// others depend on last. It keeps the secrets and the generated values: a
// later apply finds them again.
func (e *Engine) DestroyStack(ctx context.Context, s *Stack) (_ []host.ReleaseRef, retErr error) {
	defer e.recoverErr(ctx, "stack.destroy", &retErr)

	ctx, span := oplog.Start(ctx, e.logger, slog.LevelInfo, "stack.destroy", "stack", s.Name())

	out, err := e.destroyStack(ctx, s)
	span.End(ctx, err)

	return out, err
}

func (e *Engine) destroyStack(ctx context.Context, s *Stack) ([]host.ReleaseRef, error) {
	if e.releases == nil {
		return nil, ErrNoCluster
	}

	owned, err := e.releases.Owned(ctx, host.StackOwner(s.Namespace(), s.Name()))
	if err != nil {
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
		err := uninstalled(e.releases.Uninstall(writeCtx, rev.Release))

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

	vars, res, diags := e.evaluateModule(ctx, m, in.Values, facts)
	if diags.HasErrors() {
		return nil, diags
	}

	ref := host.ReleaseRef{Namespace: in.Namespace, Name: in.Release}

	moreDiags := e.checkServices(ctx, []*serviceRelease{{ref: ref, module: m.mod, result: res, inputs: vars}}, nil)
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
// applies.
func (e *Engine) ApplyInstall(ctx context.Context, rp *ReleasePlan, opts ApplyOptions) (_ ReleaseOutcome, retErr error) {
	defer e.recoverErr(ctx, "release.apply", &retErr)

	if e.releases == nil {
		return ReleaseOutcome{}, ErrNoCluster
	}

	if err := rp.checkAdopt(opts.Adopt); err != nil {
		return ReleaseOutcome{}, err
	}

	return e.applyRelease(ctx, *rp, ApplyOptions{Adopt: opts.Adopt})
}
