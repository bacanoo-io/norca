// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build integration

// The CSI volumes and the scheduler and autopilot configuration of a module
// against a running agent (NORCA_ADDR, and NORCA_TOKEN with operator and
// release rights when ACLs are enabled; make integration).

package command

import (
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
)

// operatorModule is a module of the scheduler and the autopilot
// configuration: it owns memory oversubscription, the preemption of batch
// jobs, the last contact threshold and the trailing logs.
var operatorModule = map[string]string{
	metadataFile:  "module {\n  name    = \"opsit\"\n  version = \"1.0.0\"\n}\n",
	variablesFile: "variable \"oversubscription\" {\n  default = true\n}\n\nvariable \"threshold\" {\n  default = \"300ms\"\n}\n",
	"cluster.scheduler.hcl": `scheduler_config {
  memory_oversubscription_enabled = var.oversubscription

  preemption_config {
    batch_scheduler_enabled = true
  }
}
`,
	"cluster.autopilot.hcl": `autopilot_config {
  last_contact_threshold = var.threshold
  max_trailing_logs      = 400
}
`,
}

func TestIntegration_OperatorConfigs(t *testing.T) {
	client, err := api.NewClient(api.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}

	sched, _, err := client.Operator().SchedulerGetConfiguration(nil)
	if err != nil {
		t.Fatal(err)
	}

	pilot, _, err := client.Operator().AutopilotGetConfiguration(nil)
	if err != nil {
		t.Fatal(err)
	}

	// The configuration of the agent as it was, for the tests after this
	// one: an uninstall leaves the values.
	t.Cleanup(func() {
		_, _, _ = client.Releases().Delete("opsit", &api.ReleaseDeleteOptions{Propagation: api.ReleasePropagationBackground}, nil)
		_, _, _ = client.Operator().SchedulerSetConfiguration(sched.SchedulerConfig, nil)
		_, _ = client.Operator().AutopilotSetConfiguration(pilot, nil)
	})

	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	dir := writeTree(t, operatorModule)

	clusterRun(t, exitOK, []string{"install default/opsit: revision 1"}, cmdInstall, dir, "-name", "opsit")
	checkOperatorConfigs(t, client, true, 300*time.Millisecond)

	clusterRun(t, exitOK, []string{"upgrade default/opsit: revision 2"}, cmdInstall, dir, "-name", "opsit",
		"-var", "oversubscription=false", "-var", "threshold=1s")
	checkOperatorConfigs(t, client, false, time.Second)

	// Uninstalled: the values stay.
	clusterRun(t, exitOK, []string{"uninstalled default/opsit"}, "release", "uninstall", "opsit")
	checkOperatorConfigs(t, client, false, time.Second)
}

// checkOperatorConfigs checks the fields the module owns and that the others
// kept their values.
func checkOperatorConfigs(t *testing.T, client *api.Client, oversubscription bool, threshold time.Duration) {
	t.Helper()

	sched, _, err := client.Operator().SchedulerGetConfiguration(nil)
	if err != nil {
		t.Fatal(err)
	}

	if cfg := sched.SchedulerConfig; cfg.MemoryOversubscriptionEnabled != oversubscription || !cfg.PreemptionConfig.BatchSchedulerEnabled {
		t.Errorf("scheduler configuration = %+v", cfg)
	}

	pilot, _, err := client.Operator().AutopilotGetConfiguration(nil)
	if err != nil {
		t.Fatal(err)
	}

	if pilot.LastContactThreshold != threshold || pilot.MaxTrailingLogs != 400 {
		t.Errorf("autopilot configuration = %+v", pilot)
	}
}

// volumeModule is a module of a CSI volume whose secret is a sensitive
// module variable, of a plugin the agent does not run.
var volumeModule = map[string]string{
	metadataFile:  "module {\n  name    = \"volit\"\n  version = \"1.0.0\"\n}\n",
	variablesFile: "variable \"key\" {\n  sensitive = true\n}\n",
	"data.volume.hcl": `volume "data" {
  id          = "volit-data"
  type        = "csi"
  plugin_id   = "volit-plugin"
  external_id = "vol-0123"

  capability {
    access_mode     = "single-node-writer"
    attachment_mode = "file-system"
  }

  secrets {
    key = var.key
  }
}
`,
}

// A volume is registered only with a running plugin: the release says that
// the plugin job must run before, and the secret shows nowhere.
func TestIntegration_VolumePluginMissing(t *testing.T) {
	client, err := api.NewClient(api.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_, _, _ = client.Releases().Delete("volit", &api.ReleaseDeleteOptions{Propagation: api.ReleasePropagationBackground}, nil)
	})

	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	dir := writeTree(t, volumeModule)

	const secret = "volit-s3cret"

	code, stdout, stderr := clusterRunAll(t, cmdInstall, dir, "-name", "volit", "-var", "key="+secret)
	if code != exitError || !strings.Contains(stdout+stderr, `the CSI plugin "volit-plugin" of the volume "volit-data" is not registered`) {
		t.Fatalf("install = %d\nstdout:\n%s\nstderr:\n%s\nwant the plugin refused", code, stdout, stderr)
	}

	if strings.Contains(stdout+stderr, secret) {
		t.Errorf("the output shows the secret:\n%s\n%s", stdout, stderr)
	}

	if vol, _, err := client.CSIVolumes().Info("volit-data", nil); err == nil && vol != nil {
		t.Errorf("the volume is registered: %+v", vol)
	}
}
