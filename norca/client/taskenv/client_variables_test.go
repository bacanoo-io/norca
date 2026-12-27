// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskenv

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// Whatever sets the variables of the client, the task has those of the client.
func TestBuilder_ClientVariables(t *testing.T) {
	ci.Parallel(t)
	fake := map[string]string{"NORCA_ADDR": "mine", "NORCA_DC": "mine"}
	for _, name := range structs.ClientVariables {
		fake[name] = "fake"
	}
	build := func(change func(*Builder)) *TaskEnv {
		alloc := mock.Alloc()
		b := NewBuilder(mock.Node(), alloc, alloc.Job.TaskGroups[0].Tasks[0], "global").
			SetAllocDir("/alloc").SetTaskLocalDir("/local").SetSecretsDir("/secrets")
		b.allocId = "12345678-aaaa"
		change(b)
		return b.Build()
	}
	own := build(func(*Builder) {})
	must.SliceEmpty(t, own.Refused())
	must.Eq(t, "/secrets", own.EnvMap[SecretsDir])
	must.MapNotContainsKey(t, own.EnvMap, JobParentID)

	for name, change := range map[string]func(*Builder){
		"job":      func(b *Builder) { b.envvars = fake },
		"hook":     func(b *Builder) { b.SetHookEnv("any", fake) },
		"template": func(b *Builder) { b.SetTemplateEnv(fake) },
	} {
		t.Run(name, func(t *testing.T) {
			env := build(change)
			must.Eq(t, structs.ClientVariables, env.Refused())
			must.Eq(t, "mine", env.EnvMap["NORCA_ADDR"])
			must.Eq(t, "mine", env.EnvMap["NORCA_DC"])
			for _, name := range structs.ClientVariables {
				value, ok := env.EnvMap[name]
				ownValue, ownOK := own.EnvMap[name]
				if name != JobName && name != JobID && name != AllocName {
					must.Eq(t, ownValue, value, must.Sprint(name))
				}
				must.Eq(t, ownOK, ok, must.Sprint(name))
				must.NotEq(t, "fake", value, must.Sprint(name))
				must.NotEq(t, "fake", env.EnvMapClient[name], must.Sprint(name))
			}
		})
	}

	// Another variable that refers to one of them gets the value of the client too
	env := build(func(b *Builder) {
		b.envvars = map[string]string{SecretsDir: "/etc"}
		b.SetHookEnv("any", map[string]string{"FILE": "${NORCA_SECRETS_DIR}/key"})
	})
	must.Eq(t, "/secrets/key", env.EnvMap["FILE"])
}
