// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeFiles writes files into dir, by their slash separated names.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()

	for name, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// Readers of the index ignore a field they do not know; the indexer, which
// writes the files every reader reads, does not: a field misspelt or of no
// format is a problem of the check.
func TestCheck_Strict(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		file string
		data string
	}{
		{name: "a namespace", file: "namespaces/acme.json", data: `{"name": "acme", "owner": "acme", "repositories": [], "websit": "x"}`},
		{name: "an entry", file: "modules/a/acme/web.json", data: `{"namespace": "acme", "name": "web", "versions": [], "extra": 1}`},
		{name: "the advisories", file: "advisories.json", data: `{"advisories": [], "extra": 1}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			files := map[string]string{"namespaces/acme.json": `{"name": "acme", "owner": "acme", "repositories": []}`}
			files[tt.file] = tt.data
			writeFiles(t, dir, files)

			problems, err := (&Indexer{Dir: dir}).Check(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}

			if len(problems) != 1 || !strings.Contains(problems[0], "unknown field") {
				t.Errorf("Check() = %q, want the unknown field of %s", problems, tt.file)
			}
		})
	}
}

// A listed version names one of the repositories of its namespace: an
// entry can't send its readers elsewhere (design 7.3).
func TestCheck_RepositoryOfTheNamespace(t *testing.T) {
	t.Parallel()

	const (
		listed = `"path": "modules/web", "tag": "web/v1.0.0", "commit": "0123456789abcdef0123456789abcdef01234567", ` +
			`"digest": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", ` +
			`"signatures": [{"key_id": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "signature": "MEUCIQ=="}], ` +
			`"listed": "2026-12-01"`
	)

	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"namespaces/acme.json":    `{"name": "acme", "owner": "acme", "repositories": [{"url": "git.example.com/acme/rigger", "layout": "registry"}]}`,
		"modules/a/acme/web.json": `{"namespace": "acme", "name": "web", "versions": [{"version": "1.0.0", "repository": "git.example.com/other/rigger", ` + listed + `}]}`,
	})

	problems, err := (&Indexer{Dir: dir}).Check(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}

	if len(problems) == 0 || !strings.Contains(problems[0], "git.example.com/other/rigger is not a repository of the namespace") {
		t.Errorf("Check() = %q, want the repository of another namespace named", problems)
	}
}
