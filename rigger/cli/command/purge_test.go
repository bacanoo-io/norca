// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"bytes"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// The flags as they are written.
const (
	optPrune        = "--prune"
	optPurgeSecrets = "--purge-secrets"
)

// stack apply sends the word that secrets may be deleted only with the flag.
func TestStackApply_PurgeSecrets(t *testing.T) {
	fake := startPackageAPI(t)

	root := t.TempDir()
	for name, data := range regionalFiles("") {
		writeFile(t, filepath.Join(root, "shop", name), data)
	}

	t.Chdir(root)

	for i, args := range [][]string{{cmdStack, cmdApply, shopDir, optPrune}, {cmdStack, cmdApply, shopDir, optPrune, optPurgeSecrets}} {
		var stdout, stderr bytes.Buffer

		// The fake refuses each apply after it read it.
		if code := RunProgram(t.Context(), clusterProgram, args, &stdout, &stderr); code != exitError || len(fake.requests) != i+1 {
			t.Fatalf("exit %d with %d requests\nstderr:\n%s", code, len(fake.requests), stderr.String())
		}

		if got := fake.requests[i].PurgeSecrets; got != (i == 1) {
			t.Errorf("%v sends PurgeSecrets %v", args, got)
		}
	}
}

func TestReleaseUninstall_PurgeSecrets(t *testing.T) {
	fake := &uriRecorder{}

	srv := httptest.NewServer(fake)
	defer srv.Close()

	t.Setenv("NORCA_ADDR", srv.URL)

	for i, args := range [][]string{{cmdRelease, cmdUninstall, riggerRelease}, {cmdRelease, cmdUninstall, riggerRelease, optPurgeSecrets}} {
		var stdout, stderr bytes.Buffer

		_ = RunProgram(t.Context(), clusterProgram, args, &stdout, &stderr)

		if len(fake.uris) != i+1 || strings.Contains(fake.uris[i], "purge_secrets=true") != (i == 1) {
			t.Errorf("%v sends %q\nstderr:\n%s", args, fake.uris, stderr.String())
		}
	}
}

func TestModuleInstallRequest_PurgeSecrets(t *testing.T) {
	t.Parallel()

	req, err := moduleInstallRequest(&installFlags{name: riggerRelease, address: globalModule, purgeSecrets: true})
	if err != nil || !req.PurgeSecrets {
		t.Errorf("moduleInstallRequest() = %+v, %v; want PurgeSecrets", req, err)
	}
}

// The plan says which secrets go with a namespace, and with which flag.
func TestWritePlan_Purge(t *testing.T) {
	t.Parallel()

	plan := &rigger.StackPlan{Stack: siteStack, Region: "eu", Releases: []rigger.ReleasePlan{{
		Release: host.ReleaseRef{Namespace: appsNamespace, Name: "db"}, Action: rigger.ActionRemove,
		Changes: []host.Change{{Kind: resource.KindNamespace, Name: "data", Action: host.ActionDelete, Purge: "2 secret(s)"}},
	}}}

	var out bytes.Buffer
	if err := writePlan(&out, plan, false, true); err != nil {
		t.Fatal(err)
	}

	want := "namespace data: delete (deletes its secrets too: 2 secret(s), with --purge-secrets)"
	if !strings.Contains(out.String(), want) {
		t.Errorf("the plan does not say %q:\n%s", want, out.String())
	}
}
