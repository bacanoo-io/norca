// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build integration

// The node pools of a module against a running agent (NORCA_ADDR, and
// NORCA_TOKEN with node pool and release rights when ACLs are enabled;
// make integration).

package command

import (
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
)

// poolModule is a module of a node pool, in the format of norca node pool
// apply.
var poolModule = map[string]string{
	metadataFile:  "module {\n  name    = \"poolit\"\n  version = \"1.0.0\"\n}\n",
	variablesFile: "variable \"description\" {\n  default = \"first\"\n}\n",
	"gpu.pool.hcl": `node_pool "gpu" {
  name        = "poolit-gpu"
  description = var.description

  meta {
    tier = "gpu"
  }
}
`,
}

func TestIntegration_NodePool(t *testing.T) {
	client, err := api.NewClient(api.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_, _, _ = client.Jobs().Deregister("poolit-job", true, nil)
		_, _, _ = client.Releases().Delete("poolit", &api.ReleaseDeleteOptions{Propagation: api.ReleasePropagationBackground}, nil)
	})

	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	dir := writeTree(t, poolModule)

	clusterRun(t, exitOK, []string{"install default/poolit: revision 1"}, cmdInstall, dir, "-name", "poolit")
	checkPool(t, client, "first")
	clusterRun(t, exitOK, []string{"upgrade default/poolit: revision 2"}, cmdInstall, dir, "-name", "poolit", "-var", "description=second")
	checkPool(t, client, "second")

	// A job of somebody else in the pool: the pool can't go, and the
	// uninstall says why.
	job := api.NewServiceJob("poolit-job", "poolit-job", "global", 50)
	job.NodePool = new("poolit-gpu")
	job.AddTaskGroup(api.NewTaskGroup("g", 1).AddTask(api.NewTask("t", "docker").SetConfig("image", "busybox:1.36")))

	if _, _, err := client.Jobs().Register(job, nil); err != nil {
		t.Fatal(err)
	}

	code, _, stderr := clusterRunAll(t, "release", "uninstall", "poolit")
	if code != exitError || !strings.Contains(stderr, `node pool "poolit-gpu" has non-terminal jobs`) {
		t.Fatalf("uninstall = %d, %s; want the refusal of the servers", code, stderr)
	}

	checkPool(t, client, "second")

	if _, _, err := client.Jobs().Deregister("poolit-job", true, nil); err != nil {
		t.Fatal(err)
	}

	clusterRun(t, exitOK, []string{"uninstalled default/poolit"}, "release", "uninstall", "poolit")

	if _, _, err := client.NodePools().Info("poolit-gpu", nil); err == nil {
		t.Error("the node pool is left after the uninstall")
	}

	// A built-in pool is the cluster's.
	builtin := writeTree(t, map[string]string{
		metadataFile:       poolModule[metadataFile],
		"default.pool.hcl": "node_pool \"default\" {\n  description = \"mine\"\n}\n",
	})

	code, _, stderr = clusterRunAll(t, cmdInstall, builtin, "-name", "poolit")
	if code != exitError || !strings.Contains(stderr, `the node pool "default" is built in`) {
		t.Errorf("install of the pool default = %d, %s; want it refused", code, stderr)
	}
}

// checkPool checks the node pool of the module.
func checkPool(t *testing.T, client *api.Client, description string) {
	t.Helper()

	pool, _, err := client.NodePools().Info("poolit-gpu", nil)
	if err != nil {
		t.Fatal(err)
	}

	if pool.Description != description || pool.Meta["tier"] != "gpu" {
		t.Errorf("node pool = %+v, want the description %q and the meta of the module", pool, description)
	}
}
