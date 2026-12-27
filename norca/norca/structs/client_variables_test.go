// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestTask_Validate_ClientVariables(t *testing.T) {
	ci.Parallel(t)
	validate := func(env map[string]string) error {
		job := testJob()
		job.TaskGroups[0].Tasks[0].Env = env
		return job.Validate()
	}
	for _, name := range ClientVariables {
		err := validate(map[string]string{"A": "b", name: "x"})
		must.ErrorContains(t, err, `env of task "web": `+name+" is set by the client")
	}
	must.NoError(t, validate(map[string]string{
		"NORCA_ADDR": "https://a:4646", "NORCA_TOKEN": "a", "NORCA_NAMESPACE": "b", "NORCA_REGION": "c",
		"NORCA_META_OWNER": "d", "NORCA_PORT_http": "80", "NORCA_MEMORY_LIMIT": "1", "NORCA_CPU_LIMIT": "2",
		"MY_NORCA_TASK_DIR": "e", "norca_task_dir": "f",
	}))
}
