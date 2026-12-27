// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestJob_Warnings_Variables(t *testing.T) {
	ci.Parallel(t)
	warnings := func(env, meta, jobMeta map[string]string) []string {
		job := testJob()
		job.Meta = jobMeta
		tg := job.TaskGroups[0]
		tg.Meta = nil
		task := tg.Tasks[0]
		task.Env, task.Meta = env, meta
		second := task.Copy()
		second.Name, second.Env = "second", nil
		tg.Tasks = append(tg.Tasks, second)

		var texts []string
		for _, err := range job.warnVariables() {
			texts = append(texts, err.Error())
		}
		return texts
	}

	must.SliceEmpty(t, warnings(map[string]string{
		"PATH": "${PATH}:/app/bin", "TASK": "${NORCA_TASK_NAME}", "X": "${attr.kernel.name}${UNKNOWN}$PATH",
	}, map[string]string{"a": "${NORCA_META_a}", "b": "1"}, map[string]string{"a": "job", "c-d": "2"}))

	got := warnings(map[string]string{"URL": "http://${HOST}:${PORT}/${HOST}", "HOST": "h", "PORT": "1"}, nil, nil)
	must.Len(t, 2, got)
	must.StrContains(t, got[0], `env of task "web" in group "web": URL refers to HOST, which the same block sets.`)
	must.StrContains(t, got[0], "locals")
	must.StrContains(t, got[1], "URL refers to PORT")

	// once, though both tasks have the meta of the job
	got = warnings(nil, map[string]string{"a_b": "1"}, map[string]string{"a-b": "2"})
	must.Len(t, 2, got)
	must.StrContains(t, got[0], `the keys "a-b" and "a_b" give one environment variable, NORCA_META_A_B, which has the value of "a_b"`)
	must.StrContains(t, got[1], "NORCA_META_a_b")

	got = warnings(nil, map[string]string{"a": "${NORCA_META_B}", "b": "1"}, nil)
	must.Len(t, 1, got)
	must.StrContains(t, got[0], `"a" refers to NORCA_META_B, the variable of the key "b"`)
}
