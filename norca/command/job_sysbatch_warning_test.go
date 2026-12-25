// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// The same commands tell of a volume that one node can have, for a system job too. The job is
// accepted.
func TestJobCommands_SystemVolumeOfOneNode(t *testing.T) {
	ci.Parallel(t)
	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()
	waitForNodes(t, client)

	for _, jobType := range []string{"system", "sysbatch"} {
		file := filepath.Join(t.TempDir(), "job.hcl")
		must.NoError(t, os.WriteFile(file, fmt.Appendf(nil, `
job "%[1]s" {
  type = "%[1]s"
  group "g" {
    volume "data" {
      type            = "csi"
      source          = "data"
      access_mode     = "single-node-writer"
      attachment_mode = "file-system"
    }
    task "t" {
      driver = "mock_driver"
    }
  }
}`, jobType), 0o600))
		run := func(cmd cli.Command, ui *cli.MockUi, want int, args ...string) {
			t.Helper()
			code := cmd.Run(append(args, "-address", url, file))
			out := ui.OutputWriter.String()
			must.Eq(t, want, code, must.Sprint(out, ui.ErrorWriter.String()))
			must.StrContains(t, out, `volume "data" (group "g"): access mode single-node-writer lets one allocation have it, but a `+jobType+` job`)
		}
		ui := cli.NewMockUi()
		run(&JobValidateCommand{Meta: Meta{Ui: ui}}, ui, 0)
		ui = cli.NewMockUi()
		run(&JobPlanCommand{Meta: Meta{Ui: ui}}, ui, 1) // there are changes
		ui = cli.NewMockUi()
		run(&JobRunCommand{Meta: Meta{Ui: ui}}, ui, 0, "-detach") // the volume is not registered
	}
}

// job validate and plan refuse the scaling block of a system job, as job run does.
func TestJobCommands_SystemScaling(t *testing.T) {
	ci.Parallel(t)
	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()
	waitForNodes(t, client)

	file := filepath.Join(t.TempDir(), "job.hcl")
	must.NoError(t, os.WriteFile(file, []byte(`
job "scaled" {
  type = "system"
  group "g" {
    scaling {
      min = 1
      max = 3
    }
    task "t" {
      driver = "mock_driver"
    }
  }
}`), 0o600))
	for name, want := range map[string]int{"validate": 1, "plan": 255, "run": 1} {
		ui := cli.NewMockUi()
		meta := Meta{Ui: ui}
		cmd := map[string]cli.Command{
			"validate": &JobValidateCommand{Meta: meta},
			"plan":     &JobPlanCommand{Meta: meta},
			"run":      &JobRunCommand{Meta: meta},
		}[name]
		code := cmd.Run([]string{"-address", url, file})
		out := ui.OutputWriter.String() + ui.ErrorWriter.String()
		must.Eq(t, want, code, must.Sprint(name, out))
		must.StrContains(t, out, "Task groups with job type system do not support scaling blocks", must.Sprint(name))
	}
}

// The defaults that the job file parser fills in do not count as given.
func TestJobCommands_FieldsWithoutEffect(t *testing.T) {
	ci.Parallel(t)
	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()
	waitForNodes(t, client)

	for _, tc := range []struct{ jobType, block, want string }{
		{"system", `update { max_parallel = 2 }`, ""},
		{"system", "update {\n auto_revert = true\n }", `auto_revert (group "g"): no effect in a system job`},
		{"sysbatch", "", ""},
		{"sysbatch", "reschedule {\n attempts = 2\n interval = \"1h\"\n delay = \"1m\"\n delay_function = \"constant\"\n }",
			`reschedule (group "g"): no effect in a sysbatch job`},
	} {
		file := filepath.Join(t.TempDir(), "job.hcl")
		must.NoError(t, os.WriteFile(file, fmt.Appendf(nil, `
job "fields" {
  type = %q
  group "g" {
    %s
    task "t" {
      driver = "mock_driver"
    }
  }
}`, tc.jobType, tc.block), 0o600))
		ui := cli.NewMockUi()
		code := (&JobValidateCommand{Meta: Meta{Ui: ui}}).Run([]string{"-address", url, file})
		out := ui.OutputWriter.String()
		must.Zero(t, code, must.Sprint(out, ui.ErrorWriter.String()))
		if tc.want == "" {
			must.StrNotContains(t, out, "no effect", must.Sprint(tc))
			continue
		}
		must.StrContains(t, out, tc.want, must.Sprint(tc))
	}
}

// A count of 0 is 1 in a system job, and the commands say so, also job validate without an
// agent. The job is accepted. Nothing is said when count is left out, nor in a sysbatch job,
// where 0 is 0.
func TestJobCommands_SystemCountOfZero(t *testing.T) {
	ci.Parallel(t)
	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()
	waitForNodes(t, client)

	const warning = `count = 0 (group "g"): counts as 1 in a system job`
	for _, tc := range []struct {
		name, jobType, count string
		stored               int
		warns                bool
	}{
		{name: "zero", jobType: "system", count: "count = 0", stored: 1, warns: true},
		{name: "one", jobType: "system", count: "count = 1", stored: 1},
		{name: "left-out", jobType: "system", stored: 1},
		{name: "sysbatch", jobType: "sysbatch", count: "count = 0", stored: 0},
	} {
		file := filepath.Join(t.TempDir(), "job.hcl")
		must.NoError(t, os.WriteFile(file, fmt.Appendf(nil, `
job %q {
  type = %q
  group "g" {
    %s
    task "t" {
      driver = "mock_driver"
      config {
        run_for = "10m"
      }
    }
  }
}`, tc.name, tc.jobType, tc.count), 0o600))
		run := func(what string, cmd cli.Command, ui *cli.MockUi, want int, args ...string) {
			t.Helper()
			code := cmd.Run(append(args, file))
			out := ui.OutputWriter.String()
			must.Eq(t, want, code, must.Sprint(tc.name, what, out, ui.ErrorWriter.String()))
			must.Eq(t, tc.warns, strings.Contains(out, warning), must.Sprint(tc.name, what, out))
		}
		changes := 1
		if tc.stored == 0 {
			changes = 0
		}
		ui := cli.NewMockUi()
		run("validate", &JobValidateCommand{Meta: Meta{Ui: ui}}, ui, 0, "-address", url)
		ui = cli.NewMockUi()
		run("validate without an agent", &JobValidateCommand{Meta: Meta{Ui: ui}}, ui, 0, "-address", "http://127.0.0.1:1")
		ui = cli.NewMockUi()
		run("plan", &JobPlanCommand{Meta: Meta{Ui: ui}}, ui, changes, "-address", url)
		ui = cli.NewMockUi()
		run("run", &JobRunCommand{Meta: Meta{Ui: ui}}, ui, 0, "-address", url, "-detach")

		job, _, err := client.Jobs().Info(tc.name, nil)
		must.NoError(t, err)
		must.Eq(t, tc.stored, *job.TaskGroups[0].Count, must.Sprint(tc.name))
	}
}
