// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

// The writer of HCL shows the values an expression reads beside its error:
// never a sensitive one, which it can't read without a panic either.
func TestRun_SensitiveInDiagnostics(t *testing.T) {
	t.Parallel()

	const hidden = "do-not-show-me"

	dir := writeTree(t, map[string]string{
		metadataFile:    "module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n",
		"variables.hcl": "variable \"v\" {\n  sensitive = true\n}\n",
		"x.var.hcl":     "variable \"x\" {\n  path = \"p\"\n\n  items {\n    a = var.v + 1\n  }\n}\n",
	})

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic: %v", r)
		}
	}()

	var stdout, stderr bytes.Buffer

	if code := Run(t.Context(), []string{cmdModule, cmdRender, dir, "-var", "v=" + hidden}, &stdout, &stderr); code != exitError {
		t.Fatalf("exit = %d, want %d: %s", code, exitError, stderr.String())
	}

	if out := stdout.String() + stderr.String(); strings.Contains(out, hidden) {
		t.Errorf("the output shows the sensitive value:\n%s", out)
	}
}

// The line of a file of values is not printed beside a diagnostic: it may
// hold the value of a sensitive variable (review 2026-11-28 R70).
func TestRun_SensitiveValueFileLine(t *testing.T) {
	const hidden = "do-not-show-me"

	dir := writeTree(t, map[string]string{
		metadataFile:    "module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n",
		"variables.hcl": "variable \"pw\" {\n  sensitive = true\n\n  validation {\n    min_length = 32\n  }\n}\n",
		"x.var.hcl":     "variable \"x\" {\n  path = \"p\"\n\n  items {\n    a = var.pw\n  }\n}\n",
	})
	values := filepath.Join(t.TempDir(), "my.vars.hcl")
	writeFile(t, values, "pw = \""+hidden+"\"\n")
	t.Chdir(filepath.Dir(values))

	var stdout, stderr bytes.Buffer

	if code := Run(t.Context(), []string{cmdModule, cmdRender, dir, "-f", "my.vars.hcl"}, &stdout, &stderr); code != exitError {
		t.Fatalf("exit = %d, want %d: %s", code, exitError, stderr.String())
	}

	if out := stdout.String() + stderr.String(); strings.Contains(out, hidden) || !strings.Contains(out, "my.vars.hcl line 1") {
		t.Errorf("the output shows the sensitive value, or not where it is:\n%s", out)
	}
}

// The diagnostics of a stack fetched by its address show no lines of a
// file of the working directory that has the name of one of its files.
func TestStackValidate_FetchedDiagnostics(t *testing.T) {
	const local = "LOCAL FILE OF THE SAME NAME"

	repo := greeterRepo(t, "1.0.0")
	reg, key := publishedGreeter(t, repo)

	dir := greetingStack(t, repo)
	writeFile(t, filepath.Join(dir, "examples", "world.vars.hcl"), "who = \"world\"\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "--quiet", "-m", "greeting 1.0.0")
	riggerRun(t, exitOK, nil, "stack", "publish", dir, "-key", key)
	riggerRun(t, exitOK, []string{"listed stack acme/greeting 1.0.0"}, "index", "update", "-dir", reg, "-today", "2026-11-18")

	t.Chdir(writeTree(t, map[string]string{
		"variables.hcl":  "# " + local + "\n",
		"empty.vars.hcl": "\n",
	}))

	code, stdout, stderr := riggerRunAll(t, "stack", "validate", "acme/greeting", "-f", "empty.vars.hcl")
	if code != exitError || !strings.Contains(stderr, "No value for a variable") || strings.Contains(stderr, local) {
		t.Errorf("stack validate = %d, want the diagnostic without the local file\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
}
