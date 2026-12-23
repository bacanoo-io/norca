// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// job validate, plan and run tell which blocks have no effect in a sysbatch job. Their exit
// code is the one of the job without them.
func TestJobCommands_SysBatchBlocksWithoutEffect(t *testing.T) {
	ci.Parallel(t)
	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()
	waitForNodes(t, client)

	codes := map[string]int{}
	for _, with := range []bool{false, true} {
		blocks := ""
		if with {
			blocks = `
  spread {
    attribute = "${node.datacenter}"
  }
  group "g" {
    separate {
      selector = { app = "db" }
      required = true
    }`
		} else {
			blocks = `
  group "g" {`
		}
		file := filepath.Join(t.TempDir(), "job.hcl")
		must.NoError(t, os.WriteFile(file, fmt.Appendf(nil, `
job "sysbatch-%t" {
  type = "sysbatch"
%s
    task "t" {
      driver = "mock_driver"
      config {
        run_for = "1ms"
      }
    }
  }
}`, with, blocks), 0o600))
		for _, name := range []string{"validate", "plan", "run"} {
			ui := cli.NewMockUi()
			meta := Meta{Ui: ui}
			cmd := map[string]cli.Command{
				"validate": &JobValidateCommand{Meta: meta},
				"plan":     &JobPlanCommand{Meta: meta},
				"run":      &JobRunCommand{Meta: meta},
			}[name]
			code := cmd.Run([]string{"-address", url, file})
			out := ui.OutputWriter.String()
			if !with {
				codes[name] = code
				must.StrNotContains(t, out, "no effect", must.Sprint(name))
				continue
			}
			must.Eq(t, codes[name], code, must.Sprint(name, out, ui.ErrorWriter.String()))
			must.StrContains(t, out, `spread (job), separate (group "g"): no effect in a sysbatch job`, must.Sprint(name))
		}
	}
	must.Eq(t, map[string]int{"validate": 0, "plan": 1, "run": 0}, codes)
}
