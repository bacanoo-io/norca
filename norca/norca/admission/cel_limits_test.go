// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package admission

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// evalRule evaluates a rule against a job and returns the message of the
// violation, which is empty when the rule is met.
func evalRule(t *testing.T, e *PolicyEngine, expr string, job any) string {
	t.Helper()
	policy := &structs.AdmissionPolicy{Name: "p", Action: "deny",
		Rules: []*structs.AdmissionPolicyRule{{Expression: expr, Message: "not met"}}}
	done := make(chan []*Violation, 1)
	start := time.Now()
	go func() {
		done <- e.Evaluate(context.Background(), []*structs.AdmissionPolicy{policy}, job, map[string]any{})
	}()
	select {
	case violations := <-done:
		t.Logf("%.80s: %v", expr, time.Since(start).Round(time.Millisecond))
		if len(violations) == 0 {
			return ""
		}
		return violations[0].Error()
	case <-time.After(15 * time.Second):
		t.Fatalf("still running: %s", expr)
		return ""
	}
}

// A call that does too much work is refused before it is made, with an error
// that names the function.
func TestPolicyEngine_CallLimit(t *testing.T) {
	if raceDetector {
		t.Skip("the race detector is too slow for it")
	}
	e, err := NewPolicyEngine()
	must.NoError(t, err)

	nested := "job.many"
	for range 30 {
		nested = "[" + nested + "].map(x, [x, x])"
	}
	job := map[string]any{
		"text": strings.Repeat("a", 200_000),
		"many": make([]any, 30_000),
		"re":   "(a?){100}(a?){100}(a?){100}b",
	}
	for _, tc := range []struct{ function, expr string }{
		{"lists.range", `lists.range(1000000000000).size() > 0`},
		{"lists.range", `lists.range(5000000).size() > 0`},
		{"distinct", `lists.range(900000).distinct().size() > 0`},
		{"distinct", `job.many.distinct().size() > 0`},
		{"sort", `lists.range(900000).sort().size() > 0`},
		{"sort", `dyn(lists.range(900000)).sort().size() > 0`},
		{"replace", `job.text.replace("a", job.text).size() > 0`},
		{"replace", `job.text.replace("", job.text).size() > 0`},
		{"join", `job.many.map(x, "").join(job.text).size() > 0`},
		{"indexOf", `job.text.indexOf(job.text.substring(100000) + "b") > 0`},
		{"lastIndexOf", `job.text.lastIndexOf("b" + job.text.substring(100000)) > 0`},
		{"sets.contains", `sets.contains(lists.range(30000), lists.range(30000))`},
		{"sets.equivalent", `sets.equivalent(lists.range(30000), lists.range(30000))`},
		{"sets.intersects", `sets.intersects(lists.range(30000), lists.range(30000).map(x, -x - 1))`},
		{"matches", `job.text.matches("(a?){100}(a?){100}(a?){100}b")`},
		{"matches", `job.text.matches(job.re)`},
		{"==", nested + " == " + nested},
		{"!=", nested + " != " + nested},
		{"in", nested + " in [" + nested + "]"},
		{"format", `"%s".format([` + nested + `]) != ""`},
		{"flatten", nested + `.flatten(100).size() > 0`},
	} {
		t.Run(tc.function, func(t *testing.T) {
			msg := evalRule(t, e, tc.expr, job)
			must.StrContains(t, msg, "failed to evaluate: "+tc.function+": ")
			must.StrContains(t, msg, "too much work")
		})
	}
}

// Many calls that are allowed one by one have limits together.
func TestPolicyEngine_CallsLimitTogether(t *testing.T) {
	e, err := NewPolicyEngine()
	must.NoError(t, err)

	job := map[string]any{"text": strings.Repeat("a", 100_000), "list": make([]any, 5_000)}
	doubled := "job.text"
	for range 40 {
		doubled = "[" + doubled + "].map(x, x + x)[0]"
	}
	for _, tc := range []struct{ name, expr string }{
		{"time", `lists.range(10000).all(x, job.text.matches("(a?){10}(a?){10}b") == false)`},
		{"memory of lists", `lists.range(10000).map(x, job.list.reverse()).size() > 0`},
		{"memory of strings", `lists.range(10000).map(x, job.text + string(x)).size() > 0`},
		{"doubled string", doubled + ` != ""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			must.StrContains(t, evalRule(t, e, tc.expr, job), "failed to evaluate")
			must.Less(t, 6*time.Second, time.Since(start))
		})
	}
}

// Rules on jobs of ordinary size work.
func TestPolicyEngine_OrdinaryCalls(t *testing.T) {
	e, err := NewPolicyEngine()
	must.NoError(t, err)

	tasks := make([]any, 500)
	names := make([]any, 500)
	for i := range tasks {
		names[i] = fmt.Sprintf("task-%d", i)
		env := map[string]any{}
		for j := range 40 {
			env[fmt.Sprintf("K%d", j)] = strings.Repeat("v", 50)
		}
		tasks[i] = map[string]any{"name": names[i], "n": int64(i % 50), "env": env, "image": "registry.example.com/team/app:1.2.3"}
	}
	job := map[string]any{"tasks": tasks, "names": names, "text": strings.Repeat("some text ", 2000), "pattern": "^registry[.]example[.]com/"}
	for _, expr := range []string{
		`lists.range(100000).size() == 100000`,
		`job.names.distinct().size() == 500`,
		`job.tasks.distinct().size() == 500`,
		`job.names.sort()[0] == "task-0"`,
		`job.tasks.sortBy(t, t.n)[0].n == 0`,
		`job.tasks.map(t, t.n).distinct().sort() == lists.range(50)`,
		`job.text.replace("text", "word").contains("some word some word")`,
		`job.text.replace("", "-").startsWith("-s-o-m-e-")`,
		`job.text.replace("some", "a", 1).startsWith("a text some")`,
		`job.names.join(",").split(",") == job.names`,
		`job.names.join().startsWith("task-0task-1")`,
		`job.text.indexOf("text") == 5 && job.text.lastIndexOf("some") > 5`,
		`job.text.indexOf("text", 6) == 15`,
		`sets.contains(job.names, ["task-7"]) && sets.equivalent(job.names, job.names.reverse())`,
		`!sets.intersects(job.names, ["other"])`,
		`job.tasks.all(t, t.image.matches("^registry[.]example[.]com/(team|other)/[a-z0-9-]+:.+$"))`,
		`job.tasks.all(t, t.image.matches(job.pattern))`,
		`job == job && job.tasks == job.tasks && job.tasks[0] != job.tasks[1]`,
		`job.tasks[499] in job.tasks && !("x" in job.names) && "name" in job.tasks[0]`,
		`dyn(1) in [1.0, 2.0] && dyn([1, 2]) == [1.0, 2.0] && dyn({"a": 1}) == {"a": 1.0} && null != job`,
		`"%s %d".format(["a", 5]) == "a 5" && "%s".format([job.names]).size() > 1000`,
		`[[1, 2], [3]].flatten() == [1, 2, 3] && [[[1], 2]].flatten(2) == [1, 2]`,
		`[1, 2, 3].slice(1, 3) == [2, 3] && "abc".reverse() == "cba" && "aBc".lowerAscii() == "abc"`,
		`[3, 1].sort() == [1, 3] && ["b", "a"].sort() == ["a", "b"] && dyn([3, 1]).sort() == [1, 3]`,
		`dyn("a") + "b" == "ab" && dyn(1) + 2 == 3 && [1] + [2] == [1, 2] && job.names + job.names != []`,
	} {
		t.Run("", func(t *testing.T) {
			must.Eq(t, "", evalRule(t, e, expr, job), must.Sprint(expr))
		})
	}

	// Mistakes of a rule are told as before.
	must.StrContains(t, evalRule(t, e, `job.names.sort() == job.tasks.sort()`, job), "comparable")
	must.StrContains(t, evalRule(t, e, `"a".matches(job.text + "(")`, job), "missing closing )")
	must.Error(t, e.Compile(&structs.AdmissionPolicy{Rules: []*structs.AdmissionPolicyRule{{Expression: `"a".matches("(")`}}}))
	must.ErrorContains(t, e.Compile(&structs.AdmissionPolicy{Rules: []*structs.AdmissionPolicyRule{
		{Expression: `"a".matches("` + strings.Repeat("(.{99}){10}", 200) + `")`}}}), "matches: ")
	must.ErrorContains(t, e.Compile(&structs.AdmissionPolicy{Rules: []*structs.AdmissionPolicyRule{
		{Expression: `"a".matches(r"` + strings.Repeat(`\pC|`, 400) + `")`}}}), "too complex to read")
}

// The limits hold for the rules and the migrations of object kinds too.
func TestObjectEngines_CallLimit(t *testing.T) {
	rules, err := NewObjectRuleEngine()
	must.NoError(t, err)
	kind := &structs.ObjectKind{Rules: []*structs.ObjectKindRule{{Expression: `lists.range(900000).distinct().size() > 0`}}}
	violations := rules.Evaluate(context.Background(), kind, map[string]any{}, nil, map[string]any{})
	must.Len(t, 1, violations)
	must.StrContains(t, violations[0].Error(), "distinct: ")

	migrations, err := NewMigrationEngine()
	must.NoError(t, err)
	doubled := `"x"`
	for range 40 {
		doubled = "[" + doubled + "].map(x, [x, x])"
	}
	for _, tc := range []struct{ expr, want string }{
		{`{"a": lists.range(900000).distinct()}`, "distinct: "},
		{`{"a": ` + doubled + `}`, "larger than"},
		{`{"a": lists.range(1000).map(x, self.spec.merge({"a": x}))}`, "cost limit"},
	} {
		p, err := migrations.Prepare(&structs.ObjectKindMigration{Spec: tc.expr}, 2)
		must.NoError(t, err)
		spec := map[string]any{}
		for i := range 5000 {
			spec[fmt.Sprintf("k%d", i)] = 1
		}
		start := time.Now()
		_, _, err = p.Migrate(context.Background(), map[string]any{"spec": spec}, 1, nil, nil)
		must.ErrorContains(t, err, tc.want)
		must.Less(t, 5*time.Second, time.Since(start))
	}
}

// merge and omit take a time that grows with the maps, not with the square.
func TestMigrationEngine_LargeMaps(t *testing.T) {
	e, err := NewMigrationEngine()
	must.NoError(t, err)
	p, err := e.Prepare(&structs.ObjectKindMigration{
		Spec: `self.spec.merge(self.spec).omit(self.keys).merge({"a": 1})`}, 2)
	must.NoError(t, err)

	spec, keys := map[string]any{}, []any{}
	for i := range 50_000 {
		k := fmt.Sprintf("k%d", i)
		spec[k] = int64(i)
		if i > 0 {
			keys = append(keys, k)
		}
	}
	start := time.Now()
	out, _, err := p.Migrate(context.Background(), map[string]any{"spec": spec, "keys": keys}, 1, nil, nil)
	must.NoError(t, err)
	must.Eq(t, map[string]any{"k0": 0.0, "a": 1.0}, out)
	must.Less(t, 2*time.Second, time.Since(start))
}

// A number is the same key in each of its types.
func TestMigrationEngine_NumberKeys(t *testing.T) {
	e, err := NewMigrationEngine()
	must.NoError(t, err)
	for _, expr := range []string{
		`{1: "a"}.merge({1.0: "b"}) == {1: "b"}`,
		`{1u: "a", 2: "x"}.merge({1: "b"}) == {1: "b", 2: "x"}`,
		`{1.5: "a"}.merge({1: "b"}).size() == 2`,
		`{1: "a", 2.0: "b", "c": "d"}.omit([1.0, 2u, [1]]) == {"c": "d"}`,
		`{true: "a"}.merge({true: "b"}) == {true: "b"}`,
	} {
		p, err := e.Prepare(&structs.ObjectKindMigration{Spec: `{"ok": ` + expr + `}`}, 2)
		must.NoError(t, err)
		out, _, err := p.Migrate(context.Background(), map[string]any{}, 1, nil, nil)
		must.NoError(t, err)
		must.Eq(t, map[string]any{"ok": true}, out, must.Sprint(expr))
	}
}
