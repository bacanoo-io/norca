// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/args"
)

// MetaVariablePrefix is the prefix of the environment variables with the meta
// of a task.
const MetaVariablePrefix = "NORCA_META_"

// MetaVariables returns the environment variables of the meta of a task: one
// with the key as it is written, and one with the key in capitals. A key that
// is written in capitals wins over one that is not, and among the others the
// last in alphabetical order.
func MetaVariables(meta map[string]string) map[string]string {
	variables := make(map[string]string, 2*len(meta))
	for _, k := range slices.Sorted(maps.Keys(meta)) {
		variables[MetaVariablePrefix+strings.ToUpper(k)] = meta[k]
	}
	for k, v := range meta {
		variables[MetaVariablePrefix+k] = v
	}
	return variables
}

// CleanVariables replaces the characters that the name of an environment
// variable can't have, in the names with one of the prefixes. If several names
// become the same one, the variable that had this name already wins, and among
// the others the last in alphabetical order.
func CleanVariables(variables map[string]string, prefixes ...string) map[string]string {
	cleaned := make(map[string]string, len(variables))
	for _, name := range slices.Sorted(maps.Keys(variables)) {
		clean := name
		if slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(name, p) }) {
			clean = helper.CleanEnvVar(name, '_')
		}
		if _, taken := variables[clean]; taken && clean != name {
			continue
		}
		cleaned[clean] = variables[name]
	}
	return cleaned
}

// warnVariables returns a warning for each value of env or meta that refers to
// another variable of the same block, as it does not get the value of that one,
// and for the keys of meta that give one variable.
func (j *Job) warnVariables() []error {
	var warnings []error
	warned := make(map[string]struct{})
	warn := func(format string, a ...any) {
		// the meta of the job is that of each of its tasks
		text := fmt.Sprintf(format, a...)
		if _, ok := warned[text]; !ok {
			warned[text] = struct{}{}
			warnings = append(warnings, fmt.Errorf("%s", text))
		}
	}

	for _, tg := range j.TaskGroups {
		for _, task := range tg.Tasks {
			for _, name := range slices.Sorted(maps.Keys(task.Env)) {
				for _, ref := range args.References(task.Env[name]) {
					if _, ok := task.Env[ref]; ok && ref != name {
						warn("env of task %q in group %q: %s refers to %s, which the same block sets. "+
							"It does not get that value, but the one that %s has without the block, or stays as it is written. "+
							"Use a value of a locals block for both", task.Name, tg.Name, name, ref, ref)
					}
				}
			}

			meta := j.CombinedTaskMeta(tg.Name, task.Name)
			keysOf := make(map[string][]string)
			for _, key := range slices.Sorted(maps.Keys(meta)) {
				names := []string{helper.CleanEnvVar(MetaVariablePrefix+key, '_')}
				if upper := helper.CleanEnvVar(MetaVariablePrefix+strings.ToUpper(key), '_'); upper != names[0] {
					names = append(names, upper)
				}
				for _, name := range names {
					keysOf[name] = append(keysOf[name], key)
				}
			}
			// the same rules with the keys as values name the one that wins
			own := make(map[string]string, len(meta))
			for key := range meta {
				own[key] = key
			}
			variables := MetaVariables(own)
			winners := CleanVariables(variables, MetaVariablePrefix)
			for _, name := range slices.Sorted(maps.Keys(keysOf)) {
				if keys := keysOf[name]; len(keys) > 1 {
					warn("meta: the keys %s give one environment variable, %s, which has the value of %q. Rename the keys so that each has its own",
						quoted(keys), name, winners[name])
				}
			}
			for _, key := range slices.Sorted(maps.Keys(meta)) {
				for _, ref := range args.References(meta[key]) {
					if other, ok := variables[ref]; ok && other != key {
						warn("meta: %q refers to %s, the variable of the key %q, and does not get its value: "+
							"the meta of a task can't refer to each other. Use a value of a locals block for both", key, ref, other)
					}
				}
			}
		}
	}
	return warnings
}

func quoted(texts []string) string {
	q := make([]string, len(texts))
	for i, text := range texts {
		q[i] = fmt.Sprintf("%q", text)
	}
	return strings.Join(q, " and ")
}
