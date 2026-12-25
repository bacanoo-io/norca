// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/hashicorp/go-multierror"
)

const (
	// AllocAffinityKindColocate is the kind of a rule that places a task
	// group close to the allocations matched by its selector.
	AllocAffinityKindColocate = "colocate"

	// AllocAffinityKindSeparate is the kind of a rule that places a task
	// group away from the allocations matched by its selector.
	AllocAffinityKindSeparate = "separate"

	// AllocAffinityDefaultScope is the topology domain used when a rule
	// does not set one: the node itself.
	AllocAffinityDefaultScope = "${node.unique.id}"

	// MaxAllocAffinitiesPerGroup is the maximum number of colocate and
	// separate rules (combined) a single task group may define. The cost of
	// the rules is paid once per evaluation and task group, so the limit
	// keeps that cost bounded.
	MaxAllocAffinitiesPerGroup = 8
)

// AllocAffinity is a cross-job placement rule of a task group. It relates
// the placement of the group to the allocations of other jobs (and of its own
// job) selected by the meta fields of their job and task group.
//
// A colocate rule prefers (or with Required, demands) nodes whose topology
// domain already holds a matching allocation; a separate rule prefers (or
// demands) nodes whose domain holds none. The rules apply only at placement
// time: running allocations are never moved because of them, and they are
// not symmetric.
type AllocAffinity struct {
	// Selector is the set of meta key/value pairs an allocation's job and
	// task group meta (task group values override job values) must all
	// contain for the allocation to match.
	Selector map[string]string

	// Namespace is the namespace in which matching allocations are searched.
	// Empty means the namespace of the job defining the rule.
	Namespace string

	// Scope is the node attribute interpolation that defines the topology
	// domain, for example ${node.unique.id}, ${node.datacenter} or
	// ${meta.rack}.
	Scope string

	// Weight is the preference weight in the range [-100, 100]. It is only
	// used when Required is false, and must be zero when Required is true.
	Weight int8

	// Required turns the rule into a hard feasibility filter.
	Required bool
}

// Copy returns a deep copy of the rule.
func (a *AllocAffinity) Copy() *AllocAffinity {
	if a == nil {
		return nil
	}
	na := *a
	na.Selector = maps.Clone(a.Selector)
	return &na
}

// Equal returns whether two rules are identical.
func (a *AllocAffinity) Equal(o *AllocAffinity) bool {
	if a == nil || o == nil {
		return a == o
	}
	return a.Namespace == o.Namespace &&
		a.Scope == o.Scope &&
		a.Weight == o.Weight &&
		a.Required == o.Required &&
		maps.Equal(a.Selector, o.Selector)
}

// String returns a short, stable, human readable form of the rule, used in
// placement metrics and log lines. ParseAllocAffinityText reads it back.
func (a *AllocAffinity) String() string {
	sel := strings.Join(allocAffinityPairs(a.Selector), ",")
	if _, rest := cutAllocAffinityNamespace(sel); a.Namespace != "" || rest != sel {
		// Without a namespace the slash stands for itself: a key of the selector
		// could be read as one.
		sel = a.Namespace + "/" + sel
	}
	return fmt.Sprintf("{%s} by %s", sel, a.Scope)
}

// ParseAllocAffinityText returns the namespace, empty for that of the job, and the
// selector of a rule from the text that String returns.
func ParseAllocAffinityText(text string) (namespace, selector string) {
	text = strings.TrimPrefix(text, "{")
	if end := strings.LastIndex(text, "} by "); end >= 0 {
		text = text[:end]
	}
	return cutAllocAffinityNamespace(text)
}

// allocAffinityPairs returns the pairs of a selector or of meta in the order of
// their keys.
func allocAffinityPairs(meta map[string]string) []string {
	pairs := make([]string, 0, len(meta))
	for _, k := range slices.Sorted(maps.Keys(meta)) {
		pairs = append(pairs, k+"="+meta[k])
	}
	return pairs
}

// AllocAffinityPairs returns the pairs of the meta of an allocation, for
// AllocAffinitySelectorMatches. Task group meta overrides job meta for the same key.
func AllocAffinityPairs(jobMeta, groupMeta map[string]string) []string {
	merged := make(map[string]string, len(jobMeta)+len(groupMeta))
	maps.Copy(merged, jobMeta)
	maps.Copy(merged, groupMeta)
	return allocAffinityPairs(merged)
}

// AllocAffinitySelectorMatches reports whether a rule with this text of a selector
// selects the allocation with the pairs, as Matches does with the selector itself. A
// value with a comma can make two selectors of one text: then one of them is enough.
func AllocAffinitySelectorMatches(selector string, pairs []string) bool {
	// The text is some of the pairs, in their order. ends are the places in it that
	// the pairs so far can lead to.
	ends := []int{0}
	for _, pair := range pairs {
		for _, end := range ends {
			rest, ok := strings.CutPrefix(selector[end:], pair)
			if ok && rest == "" {
				return true
			}
			if !ok || rest[0] != ',' {
				continue
			}
			if next := len(selector) - len(rest) + 1; !slices.Contains(ends, next) {
				ends = append(ends, next)
			}
		}
	}
	return false
}

// AllocAffinityFirst returns the part before the first comma of the text of a selector or
// of a pair. The text of a selector begins with a pair of each allocation that it
// matches, so it has this part in common with that pair.
func AllocAffinityFirst(text string) string {
	first, _, _ := strings.Cut(text, ",")
	return first
}

// cutAllocAffinityNamespace takes the namespace off the text of a selector. The part
// before a slash is none when it cannot be the name of one, as in example.com/role=db.
func cutAllocAffinityNamespace(text string) (namespace, selector string) {
	before, after, ok := strings.Cut(text, "/")
	if ok && (before == "" || validNamespaceName.MatchString(before)) {
		return before, after
	}
	return "", text
}

// Canonicalize sets the defaults of the rule.
func (a *AllocAffinity) Canonicalize() {
	if a.Scope == "" {
		a.Scope = AllocAffinityDefaultScope
	}
	if len(a.Selector) == 0 {
		a.Selector = nil
	}
}

// Validate validates a rule of the given kind (colocate or separate) defined
// in a job of the given type.
func (a *AllocAffinity) Validate(kind, jobType string) error {
	var mErr multierror.Error

	if len(a.Selector) == 0 {
		mErr.Errors = append(mErr.Errors, errors.New("Missing selector"))
	}
	for k := range a.Selector {
		if k == "" {
			mErr.Errors = append(mErr.Errors, errors.New("Selector keys must not be empty"))
			break
		}
	}

	if a.Namespace != "" && !validNamespaceName.MatchString(a.Namespace) {
		mErr.Errors = append(mErr.Errors, fmt.Errorf("Invalid namespace %q", a.Namespace))
	}

	if !ValidAllocAffinityScope(a.Scope) {
		mErr.Errors = append(mErr.Errors, fmt.Errorf(
			"Invalid scope %q: must be a node attribute interpolation such as ${node.unique.id}, ${node.datacenter}, ${attr.<name>} or ${meta.<name>}",
			a.Scope))
	}

	if jobType == JobTypeSystem {
		mErr.Errors = append(mErr.Errors, fmt.Errorf(
			"System jobs may not have %s rules: they run on every suitable node; use a constraint or a node pool, or a service job", kind))
	}

	if a.Required {
		if a.Weight != 0 {
			mErr.Errors = append(mErr.Errors, errors.New("Weight must not be set on a required rule"))
		}
	} else {
		if a.Weight == 0 || a.Weight < -100 || a.Weight > 100 {
			mErr.Errors = append(mErr.Errors, errors.New("Weight must be a non-zero value between -100 and 100"))
		}
	}

	return mErr.ErrorOrNil()
}

// ValidAllocAffinityScope returns whether the scope is a node attribute
// interpolation the scheduler can resolve.
func ValidAllocAffinityScope(scope string) bool {
	switch scope {
	case "${node.unique.id}", "${node.datacenter}", "${node.unique.name}",
		"${node.class}", "${node.pool}":
		return true
	}
	for _, prefix := range []string{"${attr.", "${meta."} {
		if strings.HasPrefix(scope, prefix) && strings.HasSuffix(scope, "}") &&
			len(scope) > len(prefix)+1 {
			return true
		}
	}
	return false
}

// TargetNamespace returns the namespace in which the rule looks for matching
// allocations when defined in a job of the given namespace.
func (a *AllocAffinity) TargetNamespace(jobNamespace string) string {
	if a.Namespace != "" {
		return a.Namespace
	}
	return jobNamespace
}

// Matches returns whether an allocation of a task group with the given job
// and task group meta is selected by the rule. Task group meta overrides job
// meta for the same key.
func (a *AllocAffinity) Matches(jobMeta, groupMeta map[string]string) bool {
	if len(a.Selector) == 0 {
		return false
	}
	for k, want := range a.Selector {
		v, ok := groupMeta[k]
		if !ok {
			v, ok = jobMeta[k]
		}
		if !ok || v != want {
			return false
		}
	}
	return true
}

// CopySliceAllocAffinities returns a deep copy of the rules.
func CopySliceAllocAffinities(s []*AllocAffinity) []*AllocAffinity {
	if s == nil {
		return nil
	}
	out := make([]*AllocAffinity, len(s))
	for i, a := range s {
		out[i] = a.Copy()
	}
	return out
}

// HasAllocAffinities returns whether the task group defines any colocate or
// separate rule.
func (tg *TaskGroup) HasAllocAffinities() bool {
	return len(tg.Colocate) > 0 || len(tg.Separate) > 0
}

// canonicalizeAllocAffinities sets the defaults of the colocate and separate
// rules of the task group.
func (tg *TaskGroup) canonicalizeAllocAffinities() {
	for _, a := range tg.Colocate {
		a.Canonicalize()
	}
	for _, a := range tg.Separate {
		a.Canonicalize()
	}
}

// validateAllocAffinities validates the colocate and separate rules of the
// task group.
func (tg *TaskGroup) validateAllocAffinities(j *Job) error {
	var mErr multierror.Error
	if n := len(tg.Colocate) + len(tg.Separate); n > MaxAllocAffinitiesPerGroup {
		mErr.Errors = append(mErr.Errors, fmt.Errorf(
			"Task group may define at most %d colocate and separate rules, got %d",
			MaxAllocAffinitiesPerGroup, n))
	}
	for idx, a := range tg.Colocate {
		if err := a.Validate(AllocAffinityKindColocate, j.Type); err != nil {
			mErr.Errors = append(mErr.Errors, fmt.Errorf("Colocate %d validation failed: %s", idx+1, err))
		}
	}
	for idx, a := range tg.Separate {
		if err := a.Validate(AllocAffinityKindSeparate, j.Type); err != nil {
			mErr.Errors = append(mErr.Errors, fmt.Errorf("Separate %d validation failed: %s", idx+1, err))
		}
	}
	return mErr.ErrorOrNil()
}

// choosesNodes returns whether the job chooses among the nodes that are suitable for it. A
// system or sysbatch job does not, it runs on every one of them. So the blocks for the choice,
// affinity, spread, colocate and separate, have no effect: a system job is refused with them,
// and a sysbatch job gets a warning.
func (j *Job) choosesNodes() bool {
	return j.Type != JobTypeSystem && j.Type != JobTypeSysBatch
}

// NeighbourRules returns the colocate and separate rules that hold for the allocations of the
// task group. What acts on the rules of a group gets them here.
func (j *Job) NeighbourRules(tg *TaskGroup) (colocate, separate []*AllocAffinity) {
	if !j.choosesNodes() {
		return nil, nil
	}
	return tg.Colocate, tg.Separate
}

// warnBlocksWithoutEffect returns a warning for the blocks that would choose nodes, one for
// the fields of update that need a deployment, and one for reschedule, when the job has some
// that have no effect in it. Each names them and where they are.
func (j *Job) warnBlocksWithoutEffect() []error {
	if j.choosesNodes() {
		return nil
	}
	var nodes, update, reschedule placesOfBlocks
	nodes.addConstraints(j.Constraints, "job")
	if j.Type == JobTypeSysBatch { // a system job is refused with the others
		nodes.add("affinity", len(j.Affinities) > 0, "job")
		nodes.add("spread", len(j.Spreads) > 0, "job")
	}
	for _, tg := range j.TaskGroups {
		group := fmt.Sprintf("group %q", tg.Name)
		nodes.addConstraints(tg.Constraints, group)
		if j.Type == JobTypeSystem {
			update.addDeploymentFields(tg.Update, group)
			continue
		}
		nodes.add("affinity", len(tg.Affinities) > 0, group)
		nodes.add("spread", len(tg.Spreads) > 0, group)
		nodes.add(AllocAffinityKindColocate, len(tg.Colocate) > 0, group)
		nodes.add(AllocAffinityKindSeparate, len(tg.Separate) > 0, group)
		for _, task := range tg.Tasks {
			nodes.add("affinity", len(task.Affinities) > 0, fmt.Sprintf("task %q of %s", task.Name, group))
		}
		// Without the block all of its values are zero
		reschedule.add("reschedule", tg.ReschedulePolicy != nil && *tg.ReschedulePolicy != ReschedulePolicy{}, group)
	}

	var warnings []error
	warn := func(places placesOfBlocks, why string) {
		if len(places) > 0 {
			warnings = append(warnings, fmt.Errorf("%s: no effect in a %s job, %s", places, j.Type, why))
		}
	}
	warn(nodes, "it runs on every suitable node; use a constraint, a node pool or the datacenters")
	warn(update, "it has no deployment; the next step of an update comes after stagger")
	warn(reschedule, "a failed allocation goes to no other node; use the restart block")
	return warnings
}

// CanonicalizeSubmitted canonicalizes a job that a user gives, and returns the warnings for
// what that changes: Warnings sees the job only after it. A count that was left out is not 0
// here, as the API makes it 1 before.
func (j *Job) CanonicalizeSubmitted() []error {
	var counts placesOfBlocks
	if j.Type == JobTypeSystem {
		for _, tg := range j.TaskGroups {
			counts.add("count = 0", tg.Count == 0, fmt.Sprintf("group %q", tg.Name))
		}
	}
	j.Canonicalize()
	if len(counts) == 0 {
		return nil
	}
	return []error{fmt.Errorf("%s: counts as 1 in a system job, it runs on every suitable node; stop the job to run nothing", counts)}
}

// placesOfBlocks are the names of blocks or fields, each with the places in the job where it
// is, in the order in which they were found.
type placesOfBlocks []blockPlaces

type blockPlaces struct {
	name   string
	places []string
}

func (p *placesOfBlocks) add(name string, isThere bool, place string) {
	if !isThere {
		return
	}
	i := slices.IndexFunc(*p, func(b blockPlaces) bool { return b.name == name })
	if i < 0 {
		i = len(*p)
		*p = append(*p, blockPlaces{name: name})
	}
	(*p)[i].places = append((*p)[i].places, place)
}

func (p *placesOfBlocks) addConstraints(constraints []*Constraint, place string) {
	p.add(ConstraintDistinctHosts, slices.ContainsFunc(constraints, func(c *Constraint) bool {
		return c.Operand == ConstraintDistinctHosts
	}), place)
}

// addDeploymentFields adds the fields of an update block that only a deployment reads. One
// with its default value cannot be told from one that was left out.
func (p *placesOfBlocks) addDeploymentFields(u *UpdateStrategy, place string) {
	if u == nil {
		return
	}
	d := DefaultUpdateStrategy
	p.add("canary", u.Canary != d.Canary, place)
	p.add("auto_promote", u.AutoPromote != d.AutoPromote, place)
	p.add("auto_revert", u.AutoRevert != d.AutoRevert, place)
	p.add("health_check", u.HealthCheck != d.HealthCheck, place)
	p.add("min_healthy_time", u.MinHealthyTime != d.MinHealthyTime, place)
	p.add("healthy_deadline", u.HealthyDeadline != d.HealthyDeadline, place)
	p.add("progress_deadline", u.ProgressDeadline != d.ProgressDeadline, place)
}

func (p placesOfBlocks) String() string {
	names := make([]string, len(p))
	for i, block := range p {
		names[i] = fmt.Sprintf("%s (%s)", block.name, strings.Join(block.places, ", "))
	}
	return strings.Join(names, ", ")
}

// UsesAllocAffinities returns whether any task group of the job defines a
// colocate or separate rule.
func (j *Job) UsesAllocAffinities() bool {
	for _, tg := range j.TaskGroups {
		if tg.HasAllocAffinities() {
			return true
		}
	}
	return false
}

// AllocAffinityNamespaces returns the sorted, distinct namespaces other than
// the job's own namespace in which its colocate and separate rules look for
// allocations.
func (j *Job) AllocAffinityNamespaces() []string {
	var out []string
	for _, tg := range j.TaskGroups {
		for _, rules := range [][]*AllocAffinity{tg.Colocate, tg.Separate} {
			for _, a := range rules {
				ns := a.TargetNamespace(j.Namespace)
				if ns != j.Namespace && !slices.Contains(out, ns) {
					out = append(out, ns)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}
