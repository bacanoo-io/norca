// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/hashicorp/go-multierror"
	"github.com/shoenig/test/must"
)

func TestAllocAffinity_Validate(t *testing.T) {
	ci.Parallel(t)

	valid := func() *AllocAffinity {
		return &AllocAffinity{
			Selector: map[string]string{"app": "api"},
			Scope:    "${node.unique.id}",
			Weight:   50,
		}
	}

	cases := []struct {
		name string
		mod  func(a *AllocAffinity)
		err  string
	}{
		{name: "valid preferred", mod: func(*AllocAffinity) {}},
		{name: "valid required", mod: func(a *AllocAffinity) { a.Weight = 0; a.Required = true }},
		{name: "valid negative weight", mod: func(a *AllocAffinity) { a.Weight = -100 }},
		{name: "valid attr scope", mod: func(a *AllocAffinity) { a.Scope = "${attr.platform.aws.placement.availability-zone}" }},
		{name: "valid meta scope", mod: func(a *AllocAffinity) { a.Scope = "${meta.rack}" }},
		{name: "valid namespace", mod: func(a *AllocAffinity) { a.Namespace = "other" }},
		{name: "empty selector", mod: func(a *AllocAffinity) { a.Selector = nil }, err: "Missing selector"},
		{name: "empty selector key", mod: func(a *AllocAffinity) { a.Selector[""] = "x" }, err: "Selector keys"},
		{name: "literal scope", mod: func(a *AllocAffinity) { a.Scope = "rack" }, err: "Invalid scope"},
		{name: "unknown scope", mod: func(a *AllocAffinity) { a.Scope = "${node.foo}" }, err: "Invalid scope"},
		{name: "empty meta scope", mod: func(a *AllocAffinity) { a.Scope = "${meta.}" }, err: "Invalid scope"},
		{name: "zero weight", mod: func(a *AllocAffinity) { a.Weight = 0 }, err: "Weight must be a non-zero"},
		{name: "weight too large", mod: func(a *AllocAffinity) { a.Weight = 101 }, err: "Weight must be a non-zero"},
		{name: "weight on required", mod: func(a *AllocAffinity) { a.Required = true }, err: "Weight must not be set"},
		{name: "wildcard namespace", mod: func(a *AllocAffinity) { a.Namespace = "*" }, err: "Invalid namespace"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := valid()
			tc.mod(a)
			err := a.Validate(AllocAffinityKindColocate, JobTypeService)
			if tc.err == "" {
				must.NoError(t, err)
			} else {
				must.ErrorContains(t, err, tc.err)
			}
		})
	}
}

func TestAllocAffinity_TaskGroupValidate(t *testing.T) {
	ci.Parallel(t)

	job := testJob()
	tg := job.TaskGroups[0]
	for i := 0; i < MaxAllocAffinitiesPerGroup; i++ {
		tg.Colocate = append(tg.Colocate, &AllocAffinity{
			Selector: map[string]string{"app": "api"}, Scope: AllocAffinityDefaultScope, Weight: 10})
	}
	must.NoError(t, tg.Validate(job))

	tg.Separate = append(tg.Separate, &AllocAffinity{Selector: map[string]string{"app": "x"}})
	err := tg.Validate(job)
	must.ErrorContains(t, err, "at most 8 colocate and separate rules")
	must.ErrorContains(t, err, "Separate 1 validation failed")
}

// A system job may have no colocate or separate rules, required or not, and the error names
// what to use instead. Those of a sysbatch job are checked as others are, and hold for none
// of its allocations.
func TestAllocAffinity_JobTypes(t *testing.T) {
	ci.Parallel(t)
	for _, jobType := range []string{JobTypeService, JobTypeBatch, JobTypeSystem, JobTypeSysBatch} {
		for _, kind := range []string{AllocAffinityKindColocate, AllocAffinityKindSeparate} {
			for _, weight := range []int8{0, 10} {
				rule := &AllocAffinity{Selector: map[string]string{"app": "x"}, Scope: AllocAffinityDefaultScope, Required: weight == 0, Weight: weight}
				err := rule.Validate(kind, jobType)
				if jobType != JobTypeSystem {
					must.NoError(t, err)
				} else {
					must.ErrorContains(t, err, "System jobs may not have "+kind+
						" rules: they run on every suitable node; use a constraint or a node pool, or a service job")
				}
				rule.Selector = nil
				must.ErrorContains(t, rule.Validate(kind, jobType), "Missing selector")
			}
		}
		colocate, separate := []*AllocAffinity{{Weight: 1}}, []*AllocAffinity{{Weight: 2}}
		gotColocate, gotSeparate := (&Job{Type: jobType}).NeighbourRules(&TaskGroup{Colocate: colocate, Separate: separate})
		if jobType == JobTypeSystem || jobType == JobTypeSysBatch {
			colocate, separate = nil, nil
		}
		must.Eq(t, colocate, gotColocate)
		must.Eq(t, separate, gotSeparate)
	}
}

// distinct_hosts, the fields of update for a deployment and reschedule are accepted in jobs in
// which they do nothing. A warning says so, unless they have the default value.
func TestJob_WarnsOfFieldsWithoutEffect(t *testing.T) {
	ci.Parallel(t)
	const (
		nodes      = "it runs on every suitable node; use a constraint, a node pool or the datacenters"
		deployment = "it has no deployment; the next step of an update comes after stagger"
		noOther    = "a failed allocation goes to no other node; use the restart block"
	)
	hosts := []*Constraint{{Operand: ConstraintDistinctHosts}}
	update := func(change func(*UpdateStrategy)) func(*Job) {
		return func(j *Job) {
			j.TaskGroups[0].Update = DefaultUpdateStrategy.Copy()
			change(j.TaskGroups[0].Update)
		}
	}
	for name, tc := range map[string]struct {
		add              func(*Job)
		system, sysbatch string
	}{
		"nothing": {add: func(*Job) {}},
		"distinct_hosts": {
			add:      func(j *Job) { j.Constraints, j.TaskGroups[0].Constraints = hosts, hosts },
			system:   `distinct_hosts (job, group "web"): no effect in a system job, ` + nodes,
			sysbatch: `distinct_hosts (job, group "web"): no effect in a sysbatch job, ` + nodes,
		},
		"another constraint": {add: func(j *Job) {
			j.Constraints = []*Constraint{{Operand: ConstraintDistinctProperty, LTarget: "${node.datacenter}", RTarget: "2"}}
		}},
		"steps only": {add: update(func(u *UpdateStrategy) { u.MaxParallel, u.Stagger = 3, time.Minute })},
		"canary": {
			add:    update(func(u *UpdateStrategy) { u.Canary, u.AutoPromote, u.AutoRevert = 1, true, true }),
			system: `canary (group "web"), auto_promote (group "web"), auto_revert (group "web"): no effect in a system job, ` + deployment,
		},
		"health": {
			add: update(func(u *UpdateStrategy) {
				u.HealthCheck, u.MinHealthyTime = UpdateStrategyHealthCheck_TaskStates, time.Second
				u.HealthyDeadline, u.ProgressDeadline = time.Minute, time.Hour
			}),
			system: `health_check (group "web"), min_healthy_time (group "web"), healthy_deadline (group "web"), progress_deadline (group "web"): ` +
				`no effect in a system job, ` + deployment,
		},
		"reschedule": {
			add: func(j *Job) {
				j.TaskGroups[0].ReschedulePolicy = &ReschedulePolicy{Attempts: 3, Interval: time.Hour, Delay: time.Minute, DelayFunction: "constant"}
			},
			sysbatch: `reschedule (group "web"): no effect in a sysbatch job, ` + noOther,
		},
	} {
		for jobType, want := range map[string]string{JobTypeSystem: tc.system, JobTypeSysBatch: tc.sysbatch, JobTypeService: "", JobTypeBatch: ""} {
			j := testJob()
			j.Type, j.Periodic, j.Spreads, j.Affinities, j.Constraints = jobType, nil, nil, nil, nil
			tg := j.TaskGroups[0]
			tg.Networks, tg.Update, tg.ReschedulePolicy, tg.Tasks[0].Resources.Networks = nil, nil, &ReschedulePolicy{}, nil
			tc.add(j)
			var got []string
			if err := j.Warnings(); err != nil {
				for _, e := range err.(*multierror.Error).Errors {
					if strings.Contains(e.Error(), "no effect") {
						got = append(got, e.Error())
					}
				}
			}
			if want == "" {
				must.SliceEmpty(t, got, must.Sprint(name, jobType))
				continue
			}
			must.Eq(t, []string{want}, got, must.Sprint(name, jobType))
		}
	}
}

// A sysbatch job gets one warning that names all blocks that have no effect in it, and where
// they are.
func TestJob_WarnsOfBlocksWithoutEffect(t *testing.T) {
	ci.Parallel(t)
	affinities := []*Affinity{{LTarget: "${node.class}", RTarget: "a", Operand: "=", Weight: 50}}
	spreads := []*Spread{{Attribute: "${node.datacenter}", Weight: 50}}
	rules := []*AllocAffinity{{Selector: map[string]string{"app": "x"}, Scope: AllocAffinityDefaultScope, Required: true}}
	blocks := []struct {
		want string
		add  func(*Job)
	}{
		{`affinity (job)`, func(j *Job) { j.Affinities = affinities }},
		{`affinity (group "web")`, func(j *Job) { j.TaskGroups[0].Affinities = affinities }},
		{`affinity (task "web" of group "web")`, func(j *Job) { j.TaskGroups[0].Tasks[0].Affinities = affinities }},
		{`spread (job)`, func(j *Job) { j.Spreads = spreads }},
		{`spread (group "web")`, func(j *Job) { j.TaskGroups[0].Spreads = spreads }},
		{`colocate (group "web")`, func(j *Job) { j.TaskGroups[0].Colocate = rules }},
		{`separate (group "web")`, func(j *Job) { j.TaskGroups[0].Separate = rules }},
		{`affinity (job, group "web", task "web" of group "web"), spread (job), colocate (group "web"), separate (group "web")`, func(j *Job) {
			j.Affinities, j.Spreads = affinities, spreads
			tg := j.TaskGroups[0]
			tg.Affinities, tg.Tasks[0].Affinities, tg.Colocate, tg.Separate = affinities, affinities, rules, rules
		}},
		{"", func(*Job) {}},
		// This one chooses among the devices of the node
		{"", func(j *Job) {
			j.TaskGroups[0].Tasks[0].Resources.Devices = []*RequestedDevice{{Name: "gpu", Count: 1, Affinities: affinities}}
		}},
	}
	newJob := func(jobType string) *Job {
		j := testJob()
		j.Type, j.Periodic, j.Spreads, j.Affinities = jobType, nil, nil, nil
		j.TaskGroups[0].Networks, j.TaskGroups[0].ReschedulePolicy = nil, nil
		j.TaskGroups[0].Tasks[0].Resources.Networks = nil
		return j
	}
	for _, block := range blocks {
		for _, jobType := range []string{JobTypeService, JobTypeBatch, JobTypeSystem, JobTypeSysBatch} {
			j := newJob(jobType)
			before := newJob(jobType).Warnings()
			block.add(j)
			err := j.Warnings()
			if jobType != JobTypeSysBatch || block.want == "" {
				must.Eq(t, before, err, must.Sprint(jobType, block.want))
				continue
			}
			must.Error(t, err)
			must.Len(t, 1, err.(*multierror.Error).Errors)
			must.EqError(t, err.(*multierror.Error).Errors[0], block.want+": no effect in a sysbatch job, it runs on every suitable node; "+
				"use a constraint, a node pool or the datacenters")
		}
	}
}

func TestAllocAffinity_Matches(t *testing.T) {
	ci.Parallel(t)

	a := &AllocAffinity{Selector: map[string]string{"app": "api", "tier": "web"}}
	must.True(t, a.Matches(map[string]string{"app": "api"}, map[string]string{"tier": "web"}))
	must.True(t, a.Matches(map[string]string{"app": "api", "tier": "web", "x": "y"}, nil))
	// task group meta overrides job meta
	must.False(t, a.Matches(map[string]string{"app": "api", "tier": "web"}, map[string]string{"tier": "db"}))
	must.True(t, a.Matches(map[string]string{"app": "cache", "tier": "web"}, map[string]string{"app": "api"}))
	must.False(t, a.Matches(map[string]string{"app": "api"}, nil))
	must.False(t, (&AllocAffinity{}).Matches(map[string]string{"app": "api"}, nil))
}

func TestAllocAffinity_CopyEqualCanonicalize(t *testing.T) {
	ci.Parallel(t)

	a := &AllocAffinity{Selector: map[string]string{"app": "api"}, Weight: 20}
	a.Canonicalize()
	must.Eq(t, AllocAffinityDefaultScope, a.Scope)

	b := a.Copy()
	must.True(t, a.Equal(b))
	b.Selector["app"] = "other"
	must.Eq(t, "api", a.Selector["app"])
	must.False(t, a.Equal(b))

	tg := &TaskGroup{Colocate: []*AllocAffinity{a}, Separate: []*AllocAffinity{a.Copy()}}
	ntg := tg.Copy()
	ntg.Colocate[0].Weight = 99
	ntg.Separate[0].Selector["k"] = "v"
	must.Eq(t, 20, a.Weight)
	must.MapNotContainsKey(t, tg.Separate[0].Selector, "k")

	must.Eq(t, "{other/app=api,b=c} by ${meta.rack}", (&AllocAffinity{
		Namespace: "other", Selector: map[string]string{"b": "c", "app": "api"}, Scope: "${meta.rack}",
	}).String())
}

// The text of a rule tells its namespace and its selector.
func TestParseAllocAffinityText(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct{ key, value, namespace, text string }{
		{"role", "db", "", "role=db"},
		{"role", "db", "data", "data/role=db"},
		{"example.com/role", "db", "", "example.com/role=db"},
		{"example.com/role", "db", "data", "data/example.com/role=db"},
		{"team/role", "db", "", "/team/role=db"},
		{"team/role", "db", "data", "data/team/role=db"},
		{"/role", "db", "", "//role=db"},
		{"role", "a/b=c", "", "role=a/b=c"},
		{"role", "{a} by b", "", "role={a} by b"},
	} {
		rule := &AllocAffinity{Selector: map[string]string{tc.key: tc.value}, Namespace: tc.namespace, Scope: "${meta.rack}"}
		must.Eq(t, "{"+tc.text+"} by ${meta.rack}", rule.String())
		namespace, selector := ParseAllocAffinityText(rule.String())
		must.Eq(t, tc.namespace, namespace, must.Sprint(tc.text))
		must.Eq(t, tc.key+"="+tc.value, selector, must.Sprint(tc.text))
	}
}

// The text of a selector matches where the rule does. One that can be read in more than
// one way matches when one of them does.
func TestAllocAffinitySelectorMatches(t *testing.T) {
	ci.Parallel(t)
	job := map[string]string{"app": "db", "role": "main", "example.com/tier": "one", "list": "a,b=c"}
	group := map[string]string{"role": "replica", "app.kind": "sql"}
	pairs := AllocAffinityPairs(job, group)
	for _, tc := range []struct {
		selector map[string]string
		matches  bool
	}{
		{map[string]string{"app": "db"}, true},
		{map[string]string{"app": "d"}, false},
		{map[string]string{"app": "dbx"}, false},
		{map[string]string{"role": "main"}, false},
		{map[string]string{"role": "replica"}, true},
		{map[string]string{"app": "db", "role": "replica"}, true},
		{map[string]string{"app": "db", "role": "main"}, false},
		{map[string]string{"app": "db", "app.kind": "sql", "example.com/tier": "one", "role": "replica"}, true},
		{map[string]string{"app": "db", "zone": "a"}, false},
		{map[string]string{"zone": "a"}, false},
		{map[string]string{"list": "a,b=c", "role": "replica"}, true},
	} {
		must.Eq(t, tc.matches, (&AllocAffinity{Selector: tc.selector}).Matches(job, group), must.Sprint(tc.selector))
		_, text := ParseAllocAffinityText((&AllocAffinity{Selector: tc.selector}).String())
		must.Eq(t, tc.matches, AllocAffinitySelectorMatches(text, pairs), must.Sprint(tc.selector))
	}
	for _, meta := range []map[string]string{{"a": "x,b=y"}, {"a": "x", "b": "y"}} {
		must.True(t, AllocAffinitySelectorMatches("a=x,b=y", AllocAffinityPairs(meta, nil)), must.Sprint(meta))
	}
}

func TestAllocAffinity_JobNamespaces(t *testing.T) {
	ci.Parallel(t)

	job := testJob()
	must.False(t, job.UsesAllocAffinities())
	job.TaskGroups[0].Colocate = []*AllocAffinity{
		{Selector: map[string]string{"a": "b"}, Namespace: "zeta"},
		{Selector: map[string]string{"a": "b"}},
	}
	job.TaskGroups[0].Separate = []*AllocAffinity{
		{Selector: map[string]string{"a": "b"}, Namespace: "alpha"},
		{Selector: map[string]string{"a": "b"}, Namespace: "zeta"},
		{Selector: map[string]string{"a": "b"}, Namespace: job.Namespace},
	}
	must.True(t, job.UsesAllocAffinities())
	must.Eq(t, []string{"alpha", "zeta"}, job.AllocAffinityNamespaces())
}

func TestAllocAffinity_TaskGroupDiff(t *testing.T) {
	ci.Parallel(t)

	old := &TaskGroup{Name: "web", Colocate: []*AllocAffinity{{
		Selector: map[string]string{"app": "api"}, Scope: "${node.unique.id}", Weight: 50,
	}}}
	new := &TaskGroup{Name: "web", Colocate: []*AllocAffinity{{
		Selector: map[string]string{"app": "api"}, Scope: "${node.unique.id}", Weight: 50,
	}}, Separate: []*AllocAffinity{{
		Selector: map[string]string{"app": "cache"}, Scope: "${meta.zone}", Required: true,
	}}}

	diff, err := old.Diff(new, false)
	must.NoError(t, err)
	must.Eq(t, DiffTypeEdited, diff.Type)
	must.Len(t, 1, diff.Objects)
	obj := diff.Objects[0]
	must.Eq(t, "Separate", obj.Name)
	must.Eq(t, DiffTypeAdded, obj.Type)

	fields := make(map[string]string)
	for _, f := range obj.Fields {
		fields[f.Name] = f.New
	}
	must.Eq(t, map[string]string{
		"Required":      "true",
		"Scope":         "${meta.zone}",
		"Selector[app]": "cache",
		"Weight":        "0",
	}, fields)
}
