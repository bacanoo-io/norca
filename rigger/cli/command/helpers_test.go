// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The files and the messages of the tests.
const (
	metadataFile = "metadata.hcl"
	isValid      = "is valid"
)

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()

	dir := t.TempDir()

	for name, data := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

// replaced returns a function that tells whether the file at p is another
// file than it is now: written beside it and renamed over it, which is what
// a reader and a run that is cut need, not written in place.
func replaced(t *testing.T, p string) func() bool {
	t.Helper()

	before, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}

	// On Windows a FileInfo reads what tells files apart from the path when
	// it is first compared: now, while the path still names this file.
	os.SameFile(before, before)

	return func() bool {
		t.Helper()

		after, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}

		return !os.SameFile(before, after)
	}
}

// riggerRun runs the rigger program and checks its exit code and output.
func riggerRun(t *testing.T, code int, wants []string, args ...string) string {
	t.Helper()

	return programRun(t, Program{Name: "rigger", Completion: true}, code, wants, args...)
}

// clusterProgram is the program that talks to a cluster, as norca runs it.
var clusterProgram = Program{Name: "norca rigger", Version: "(built into Norca v9.9.9)", Cluster: true}

// clusterRun runs norca rigger, the program that talks to a cluster, and
// checks its exit code and output.
func clusterRun(t *testing.T, code int, wants []string, args ...string) string {
	t.Helper()

	return programRun(t, clusterProgram, code, wants, args...)
}

// levelWarn is the log level the helpers run the programs with.
const levelWarn = "warn"

// clusterRunAll runs norca rigger and returns its exit code, standard
// output and standard error.
func clusterRunAll(t *testing.T, args ...string) (int, string, string) {
	t.Helper()

	var stdout, stderr bytes.Buffer

	code := RunProgram(t.Context(), clusterProgram, append([]string{flagLogLevel, levelWarn}, args...), &stdout, &stderr)

	return code, stdout.String(), stderr.String()
}

// clusterRunErr runs norca rigger and checks that it fails with want in
// its standard error.
func clusterRunErr(t *testing.T, want string, args ...string) {
	t.Helper()

	code, _, stderr := clusterRunAll(t, args...)
	if code != exitError || !strings.Contains(stderr, want) {
		t.Fatalf("norca rigger %s = %d, want an error with %q:\n%s", strings.Join(args, " "), code, want, stderr)
	}
}

// programRun runs prog and checks its exit code and output.
func programRun(t *testing.T, prog Program, code int, wants []string, args ...string) string {
	t.Helper()

	var stdout, stderr bytes.Buffer

	got := RunProgram(t.Context(), prog, append([]string{flagLogLevel, levelWarn}, args...), &stdout, &stderr)
	if got != code {
		t.Fatalf("%s %s = %d, want %d\nstdout:\n%s\nstderr:\n%s", prog.Name, strings.Join(args, " "), got, code, stdout.String(), stderr.String())
	}

	for _, want := range wants {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("%s %s: stdout does not contain %q:\n%s", prog.Name, strings.Join(args, " "), want, stdout.String())
		}
	}

	return stdout.String()
}

// The test is not parallel: it owns the releases and the stack "riggerit" of
// the agent.
