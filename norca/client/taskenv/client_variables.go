// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskenv

import "github.com/bacanoo-io/norca/norca/norca/structs"

// clientVariables are the values of structs.ClientVariables for a task. The servers refuse a
// job that sets one of them. What they cannot see, as the variables of a template, does not
// change them here.
type clientVariables map[string]string

// clientVariablesOf returns the values in env, to which nothing of the job was added yet.
func clientVariablesOf(env map[string]string) clientVariables {
	values := make(clientVariables, len(structs.ClientVariables))
	for _, name := range structs.ClientVariables {
		if value, ok := env[name]; ok {
			values[name] = value
		}
	}
	return values
}

// restore sets the variables in env to the values of the client. One that the client does not
// have for this task is not set.
func (c clientVariables) restore(env map[string]string) {
	for _, name := range structs.ClientVariables {
		if value, ok := c[name]; ok {
			env[name] = value
		} else {
			delete(env, name)
		}
	}
}

// Refused returns the variables that something of the job tried to set and that only the client
// sets. The task has the values of the client.
func (t *TaskEnv) Refused() []string { return t.refused }

func (b *Builder) refusedVariables() []string {
	sources := []map[string]string{b.envvars, b.templateEnv}
	for _, env := range b.hookEnvs {
		sources = append(sources, env)
	}
	var names []string
	for _, name := range structs.ClientVariables {
		for _, env := range sources {
			if _, ok := env[name]; ok {
				names = append(names, name)
				break
			}
		}
	}
	return names
}
