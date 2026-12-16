// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"bytes"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"

	rigger "github.com/bacanoo-io/norca/rigger"
)

// An apply that ended at the approval gate of a job says that its
// deployments wait for approval, below the line of the release.
func TestWriteOperation_Gate(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	op := &api.RiggerOperation{Name: "apps-apply-1", Status: api.RiggerOperationStatus{
		Phase: "Succeeded",
		Outcomes: []api.RiggerOperationRelease{
			{
				Namespace: appsNamespace, Release: riggerRelease, Action: string(rigger.ActionUpgrade), Revision: 2,
				Gate: "waits for approval: deployment d1 of job default/web waits for approval (norca deployment run d1)",
			},
			{Namespace: appsNamespace, Release: "db", Action: string(rigger.ActionInstall), Revision: 1},
		},
	}}

	if err := writeOperation(&out, op); err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("output %q, want three lines", out.String())
	}

	if !strings.Contains(lines[1], "approval gate: waits for approval") || !strings.Contains(lines[1], "norca deployment run d1") {
		t.Errorf("line %q, want the gate of the release", lines[1])
	}

	if strings.Contains(lines[2], "approval gate") {
		t.Errorf("line %q: a release without a gate has no gate line", lines[2])
	}
}

// An install whose release waits at an approval gate says so below the
// line of its revision, before the next steps of its module.
func TestWriteInstalled_Gate(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	resp := &api.RiggerInstallResponse{
		Action:    string(rigger.ActionUpgrade),
		Revision:  2,
		Gate:      "waits for approval: deployment d1 of job default/web waits for approval (norca deployment run d1)",
		NextSteps: "open the web page",
	}

	if err := writeInstalled(&out, appsNamespace+"/"+riggerRelease, resp); err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) < 3 {
		t.Fatalf("output %q, want the revision, the gate and the next steps", out.String())
	}

	if !strings.Contains(lines[0], "revision 2") {
		t.Errorf("line %q, want the revision", lines[0])
	}

	if !strings.Contains(lines[1], "approval gate: waits for approval") || !strings.Contains(lines[1], "norca deployment run d1") {
		t.Errorf("line %q, want the gate of the release", lines[1])
	}

	if !strings.Contains(out.String(), "open the web page") {
		t.Errorf("output %q, want the next steps", out.String())
	}

	out.Reset()

	resp.Gate = ""
	if err := writeInstalled(&out, appsNamespace+"/"+riggerRelease, resp); err != nil {
		t.Fatal(err)
	}

	if strings.Contains(out.String(), "approval gate") {
		t.Errorf("output %q: an install without a gate has no gate line", out.String())
	}
}
