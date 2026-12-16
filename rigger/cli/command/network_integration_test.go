// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build integration

// The network policies, admin network policies and service intentions of a
// module against a running agent (NORCA_ADDR, and NORCA_TOKEN when ACLs are
// enabled; make integration).

package command

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
)

// networkModule is a module of an admin network policy, a network policy
// and a service intention, in the namespace of the release.
var networkModule = map[string]string{
	metadataFile:  "module {\n  name    = \"netit\"\n  version = \"1.0.0\"\n}\n",
	variablesFile: "variable \"source\" {\n  default = \"web\"\n}\n\nvariable \"description\" {\n  default = \"first\"\n}\n",
	"no-metadata.admin-network.hcl": `admin_network_policy "no-metadata" {
  name       = "netit-no-metadata"
  priority   = 10
  namespaces = ["*"]

  egress {
    action = "deny"

    to {
      cidr = ["169.254.169.254/32"]
    }
  }
}
`,
	"db.network.hcl": `network_policy "db" {
  name        = "netit-db"
  description = var.description

  selector {
    app = "netit-db"
  }

  ingress {
    from {
      selector {
        app = var.source
      }
    }
    ports = ["5432/tcp"]
  }
}
`,
	"to-db.intention.hcl": `intention "to-db" {
  source      = var.source
  destination = "netit-db"
  action      = "allow"
  description = var.description
}
`,
}

func TestIntegration_NetworkKinds(t *testing.T) {
	client, err := api.NewClient(api.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_, _, _ = client.Releases().Delete("netit", &api.ReleaseDeleteOptions{Propagation: api.ReleasePropagationBackground}, nil)
	})

	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	dir := writeTree(t, networkModule)

	clusterRun(t, exitOK, []string{"install default/netit: revision 1"}, cmdInstall, dir, "-name", "netit")
	checkNetwork(t, client, "web", "first")

	// A new description changes each in place.
	clusterRun(t, exitOK, []string{"upgrade default/netit: revision 2"}, cmdInstall, dir, "-name", "netit", "-var", "description=second")
	checkNetwork(t, client, "web", "second")

	// A new source is a new intention: the old one is gone.
	clusterRun(t, exitOK, []string{"upgrade default/netit: revision 3"}, cmdInstall, dir, "-name", "netit",
		"-var", "description=second", "-var", "source=api")
	checkNetwork(t, client, "api", "second")

	if _, _, err := client.ServiceIntentions().Info("default", "web", "netit-db", nil); err == nil {
		t.Error("the intention of the old source is left")
	}

	clusterRun(t, exitOK, []string{"uninstalled default/netit"}, "release", "uninstall", "netit")

	if _, _, err := client.NetworkPolicies().Info("netit-db", nil); err == nil {
		t.Error("the network policy is left after the uninstall")
	}

	if _, _, err := client.NetworkPolicies().AdminInfo("netit-no-metadata", nil); err == nil {
		t.Error("the admin network policy is left after the uninstall")
	}

	if _, _, err := client.ServiceIntentions().Info("default", "api", "netit-db", nil); err == nil {
		t.Error("the intention is left after the uninstall")
	}
}

// checkNetwork checks the network kinds of the module: the intention of
// source and the descriptions.
func checkNetwork(t *testing.T, client *api.Client, source, description string) {
	t.Helper()

	policy, _, err := client.NetworkPolicies().Info("netit-db", nil)
	if err != nil {
		t.Fatal(err)
	}

	if policy.Description != description || policy.Namespace != "default" || policy.Ingress[0].Peers[0].Selector["app"] != source {
		t.Errorf("network policy = %+v", policy)
	}

	admin, _, err := client.NetworkPolicies().AdminInfo("netit-no-metadata", nil)
	if err != nil {
		t.Fatal(err)
	}

	if admin.Priority != 10 || admin.Egress[0].Action != "deny" {
		t.Errorf("admin network policy = %+v", admin)
	}

	intention, _, err := client.ServiceIntentions().Info("default", source, "netit-db", nil)
	if err != nil {
		t.Fatal(err)
	}

	if intention.Action != "allow" || intention.Description != description || intention.Namespace != "default" {
		t.Errorf("intention = %+v", intention)
	}
}
