// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
)

// TestJob_NextPeriodicLaunch tests what the commands print as the next launch of a periodic
// job, with a launch in the future and without one.
func TestJob_NextPeriodicLaunch(t *testing.T) {
	ci.Parallel(t)
	srv, _, url := testServer(t, false, nil)
	defer srv.Shutdown()

	for _, tc := range []struct {
		name, crons          string
		runs, status, plan   string
		notInRun, notInOther string
	}{
		{
			name: "every-year", crons: `["0 0 1 1 *"]`,
			runs:       "Approximate next launch time: 2",
			status:     `Next Periodic Launch\s+= 2\d{3}-01-01T00:00:00Z \(.+ from now\)`,
			plan:       "next periodic launch would be at 2",
			notInOther: "no launch in the future",
		},
		{
			name: "never", crons: `["0 0 31 2 *"]`,
			runs:     "The job has no launch in the future",
			status:   `Next Periodic Launch\s+= none \(no launch in the future\)`,
			plan:     `cron spec "0 0 31 2 *" has no launch in the future`,
			notInRun: "Approximate next launch time", notInOther: "from now",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "job.hcl")
			must.NoError(t, os.WriteFile(file, []byte(`
job "`+tc.name+`" {
  type = "batch"
  periodic {
    crons = `+tc.crons+`
  }
  group "g" {
    task "t" {
      driver = "mock_driver"
    }
  }
}`), 0o600))

			ui := cli.NewMockUi()
			plan := &JobPlanCommand{Meta: Meta{Ui: ui}}
			must.Eq(t, 1, plan.Run([]string{"-address=" + url, file}), must.Sprint(ui.ErrorWriter.String()))
			must.StrContains(t, ui.OutputWriter.String(), tc.plan)
			must.StrNotContains(t, ui.OutputWriter.String(), "0001-01-01")

			ui = cli.NewMockUi()
			run := &JobRunCommand{Meta: Meta{Ui: ui}}
			must.Zero(t, run.Run([]string{"-address=" + url, file}), must.Sprint(ui.ErrorWriter.String()))
			must.StrContains(t, ui.OutputWriter.String(), tc.runs)
			if tc.notInRun != "" {
				must.StrNotContains(t, ui.OutputWriter.String(), tc.notInRun)
			}

			ui = cli.NewMockUi()
			status := &JobStatusCommand{Meta: Meta{Ui: ui}}
			must.Zero(t, status.Run([]string{"-address=" + url, "-short", tc.name}), must.Sprint(ui.ErrorWriter.String()))
			must.RegexMatch(t, regexp.MustCompile(tc.status), ui.OutputWriter.String())
			must.StrNotContains(t, ui.OutputWriter.String(), tc.notInOther)
		})
	}
}
