// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package taskrunner

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	ctestutil "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// A task that runs as another user puts links in place of its token files and of its
// log pipes, and ends. When it is started again, it has its files and logs, and the
// files that the links lead to are as they were.
func TestTaskFiles_RestartWithPlantedLinks(t *testing.T) {
	ci.Parallel(t)
	ctestutil.ExecCompatible(t)

	host := filepath.Join(t.TempDir(), "host")
	must.NoError(t, os.Mkdir(host, 0o700))
	must.NoError(t, os.WriteFile(filepath.Join(host, "file"), []byte(hostContent), 0o600))

	alloc := mock.BatchAlloc()
	task := alloc.Job.TaskGroups[0].Tasks[0]
	alloc.Job.TaskGroups[0].RestartPolicy = &structs.RestartPolicy{
		Attempts: 1, Interval: time.Hour, Delay: 0, Mode: structs.RestartPolicyModeFail,
	}
	task.RestartPolicy = alloc.Job.TaskGroups[0].RestartPolicy
	task.User = "nobody"
	task.Driver = "raw_exec"
	task.Vault = &structs.Vault{Policies: []string{"default"}}
	alloc.SignedIdentities = map[string]string{task.Name: "identity"}
	task.Identity = &structs.WorkloadIdentity{File: true}
	task.Config = map[string]any{
		"command": "/bin/bash",
		"args": []string{"-c", `
set -e
cd "$NORCA_TASK_DIR/.."
echo "start $(id -u) $(cat secrets/norca_token) $(stat -c '%F %a %u' secrets/norca_token)"
if [ -e local/again ]; then exit 0; fi
touch local/again
sleep 1
ln -sfn "` + host + `/file" secrets/norca_token
ln -sfn "` + host + `/file" secrets/vault_token
for fifo in ../alloc/logs/.*.fifo; do ln -sfn "` + host + `/file" "$fifo"; done
exit 1
`},
	}

	tr, _, cleanup := runTestTaskRunner(t, alloc, task.Name)
	defer cleanup()
	testWaitForTaskToDie(t, tr)

	assertUnchanged(t, host)
	state := tr.TaskState()
	must.Eq(t, 1, state.Restarts)
	must.False(t, state.Failed, must.Sprintf("%v", state.Events))
	const start = "start 65534 identity regular file 600 65534\n"
	must.Wait(t, wait.InitialSuccess( // logmon writes the last lines a moment later
		wait.ErrorFunc(func() error {
			log, err := os.ReadFile(filepath.Join(tr.taskDir.LogDir, task.Name+".stdout.0"))
			if err == nil && string(log) != start+start {
				err = fmt.Errorf("the log is %q", log)
			}
			return err
		}),
		wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond),
	))
}
