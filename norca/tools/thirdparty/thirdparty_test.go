// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	cases := []struct {
		name string
		text string
		want []string
	}{
		{"mit", `Copyright (c) 2020 A

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction... The above copyright notice and this
permission notice shall be included in all copies or substantial portions.`, []string{"MIT"}},
		{"bsd3", `Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are met:
* Neither the name of Google Inc. nor the names of its contributors may be used`, []string{"BSD-3-Clause"}},
		{"bsd2", `Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are met:
1. Redistributions of source code must retain the above copyright notice.`, []string{"BSD-2-Clause"}},
		{"isc", `Permission to use, copy, modify, and/or distribute this software for any
purpose with or without fee is hereby granted, provided that the above
copyright notice and this permission notice appear in all copies.`, []string{"ISC"}},
		{"apache", "Apache License\nVersion 2.0, January 2004\nTERMS AND CONDITIONS", []string{"Apache-2.0"}},
		{"mpl", "Mozilla Public License, version 2.0\n\n1. Definitions", []string{"MPL-2.0"}},
		// The MPL names the GNU licenses as Secondary Licenses; that alone
		// is not a GNU license.
		{"mpl-secondary", "Mozilla Public License Version 2.0\nSecondary License means either the GNU General Public License, Version 2.0, the GNU Lesser General Public License", []string{"MPL-2.0"}},
		{"gpl", "GNU GENERAL PUBLIC LICENSE\nEveryone is permitted to copy and distribute verbatim copies of this license document", []string{"GPL-family"}},
		{"busl", "Business Source License 1.1\nParameters", []string{"BUSL-1.1"}},
		{"dual", "MIT section: Permission is hereby granted, free of charge, to any person obtaining a copy ... The above copyright notice and this permission notice shall be included\n\nApache License\nVersion 2.0", []string{"Apache-2.0", "MIT"}},
		{"unknown", "All rights reserved.", nil},
	}
	for _, c := range cases {
		got := licenseIDs([]textFile{{Text: c.text}})
		if len(got) == 0 {
			got = nil
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestExprAllowed(t *testing.T) {
	allowed := setOf("MIT", "Apache-2.0")
	for expr, want := range map[string]bool{
		"MIT":                                  true,
		"(MIT OR GPL-3.0)":                     true,
		"MIT AND GPL-3.0":                      false,
		"(MIT AND Apache-2.0)":                 true,
		"GPL-2.0 WITH Classpath-exception-2.0": false,
		"BSD":                                  false,
		"MIT OR":                               false,
		"":                                     false,
	} {
		if got := exprAllowed(expr, allowed); got != want {
			t.Errorf("exprAllowed(%q) = %v, want %v", expr, got, want)
		}
	}
}

func TestParseYarnLock(t *testing.T) {
	lock := `# yarn lockfile v1


"@scope/a@^1.0.0", "@scope/a@^1.1.0":
  version "1.2.0"
  resolved "https://registry.yarnpkg.com/@scope/a/-/a-1.2.0.tgz#abc"
  integrity sha512-AAAA
  dependencies:
    b "~2.0.0"
  optionalDependencies:
    "c" "^3.0.0"

b@~2.0.0:
  version "2.0.1"
`
	m, err := parseYarnLock([]byte(lock))
	if err != nil {
		t.Fatal(err)
	}
	a := m["@scope/a@^1.1.0"]
	if a == nil || a != m["@scope/a@^1.0.0"] {
		t.Fatalf("entry for @scope/a not shared: %v", m)
	}
	if a.Version != "1.2.0" || !strings.HasSuffix(a.Resolved, "#abc") || a.Integrity != "sha512-AAAA" {
		t.Errorf("unexpected entry %+v", a)
	}
	if want := map[string]string{"b": "~2.0.0", "c": "^3.0.0"}; !reflect.DeepEqual(a.Dependencies, want) {
		t.Errorf("dependencies = %v, want %v", a.Dependencies, want)
	}
	if m["b@~2.0.0"].Version != "2.0.1" {
		t.Errorf("b: %+v", m["b@~2.0.0"])
	}
}

func TestNormalizeText(t *testing.T) {
	bom, cr, ff := string(rune(0xFEFF)), string(rune(13)), string(rune(12))
	in := bom + cr + "\n" + cr + "\nline one  " + cr + "\nline" + ff + "two\t" + cr + "\n" + cr + "\n"
	if got, want := normalizeText(in), "line one\nlinetwo"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestFence(t *testing.T) {
	if got := fence("a ``` b"); got != "````" {
		t.Errorf("got %q", got)
	}
	if got := fence("plain"); got != "```" {
		t.Errorf("got %q", got)
	}
}

func TestFindSourceCopy(t *testing.T) {
	for path, want := range map[string]string{
		"github.com/bacanoo-io/norca/norca/secretstore/ubix":                  "github.com/cwolsen7905/ubixvault",
		"github.com/bacanoo-io/norca/norca/secretstore/ubix/internal/barrier": "github.com/cwolsen7905/ubixvault",
		"github.com/bacanoo-io/norca/norca/secretstore/ubix/export/core":      "github.com/cwolsen7905/ubixvault",
		"github.com/bacanoo-io/norca/norca/secretstore":                       "",
		"github.com/bacanoo-io/norca/norca/secretstore/ubixother":             "",
		"github.com/bacanoo-io/norca/norca/norca":                             "",
	} {
		got := ""
		if c := findSourceCopy(path); c != nil {
			got = c.Path
		}
		if got != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
}

const (
	mitText = "Permission is hereby granted, free of charge, to any person obtaining a copy ... " +
		"The above copyright notice and this permission notice shall be included"
	gplText  = "GNU GENERAL PUBLIC LICENSE\nEveryone is permitted to copy and distribute verbatim copies of this license document"
	noneText = "All rights reserved. You may not redistribute this software."
)

// Every license file of an npm package counts, whatever its package.json
// declares.
func TestCollectNPM_LicenseFiles(t *testing.T) {
	for _, tt := range []struct {
		name     string
		declared string
		files    map[string]string
		problems []string
	}{
		{name: "the file says what is declared", declared: "MIT", files: map[string]string{"LICENSE": mitText}},
		{name: "declared, without a file", declared: "MIT"},
		{name: "a file only", files: map[string]string{"LICENSE": mitText}},
		{name: "another license in the file", declared: "MIT", files: map[string]string{"LICENSE": gplText},
			problems: []string{"npm x@1.0.1: license GPL-family of LICENSE is not on the allow-list; via x@1.0.1"}},
		{name: "a second file with another license", declared: "MIT", files: map[string]string{"LICENSE": mitText, "LICENSE-2": gplText},
			problems: []string{"npm x@1.0.1: license GPL-family of LICENSE-2 is not on the allow-list; via x@1.0.1"}},
		{name: "a file of no known license", declared: "MIT", files: map[string]string{"LICENSE": noneText},
			problems: []string{"npm x@1.0.1: no license recognized in LICENSE; via x@1.0.1"}},
		{name: "a file that is not allowed only", files: map[string]string{"LICENSE": gplText},
			problems: []string{"npm x@1.0.1: license GPL-family of LICENSE is not on the allow-list; via x@1.0.1"}},
		{name: "a declared license that is not allowed", declared: "GPL-3.0", files: map[string]string{"LICENSE": mitText},
			problems: []string{`npm x@1.0.1: license "GPL-3.0" is not on the allow-list (license files: LICENSE); via x@1.0.1`}},
		{name: "nothing", problems: []string{"npm x@1.0.1: no declared or recognized license (license files: none); via x@1.0.1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := writeUI(t, "x", tt.declared, tt.files)
			src, err := newNPMSource(dir, t.TempDir(), true)
			if err != nil {
				t.Fatal(err)
			}
			_, problems, err := collectNPM(dir, src)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(problems, tt.problems) {
				t.Errorf("got %q, want %q", problems, tt.problems)
			}
		})
	}
}

// Every license file of a Go module counts, not only one that is recognized.
func TestResolveGoLicenses_LicenseFiles(t *testing.T) {
	for _, tt := range []struct {
		name     string
		files    map[string]string
		problems []string
	}{
		{name: "one file", files: map[string]string{"LICENSE": mitText}},
		{name: "a second file of no known license", files: map[string]string{"LICENSE": mitText, "LICENSE.engine": noneText},
			problems: []string{"example.com/m@v1.0.0: no license recognized in LICENSE.engine"}},
		{name: "a second file with another license", files: map[string]string{"LICENSE": mitText, "COPYING": gplText},
			problems: []string{"example.com/m@v1.0.0: license GPL-family of COPYING is not on the allow-list"}},
		{name: "no file", problems: []string{"example.com/m@v1.0.0: no license file"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, tt.files)
			m := &goModule{Path: "example.com/m", Version: "v1.0.0", Dir: dir, PkgDirs: map[string]bool{dir: true}}
			problems, err := resolveGoLicenses("", map[string]*goModule{m.key(): m})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(problems, tt.problems) {
				t.Errorf("got %q, want %q", problems, tt.problems)
			}
		})
	}
}

// writeUI lays out a UI directory with one installed dependency, whose
// package.json declares the license and which has the license files.
func writeUI(t *testing.T, name, license string, licenseFiles map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"package.json": `{"dependencies": {"` + name + `": "^1.0.0"}}`,
		"yarn.lock": "# yarn lockfile v1\n\n" + name + "@^1.0.0:\n  version \"1.0.1\"\n" +
			"  resolved \"https://registry.yarnpkg.com/" + name + "/-/" + name + "-1.0.1.tgz#x\"\n",
		"node_modules/" + name + "/package.json": `{"name": "` + name + `", "version": "1.0.1", "license": "` + license + `"}`,
	}
	for n, text := range licenseFiles {
		files["node_modules/"+name+"/"+n] = text
	}
	writeFiles(t, dir, files)
	return dir
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for p, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSBOMVersion(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"norca/version/version.go": "package version\n\nvar (\n\tVersion = \"1.6.5\"\n\n\tNorcaVersion = \"0.3.0\"\n)\n",
	})
	for _, tt := range []struct {
		flag, want, err string
	}{
		{flag: "", want: "0.3.0"},
		{flag: "0.3.0", want: "0.3.0"},
		{flag: "0.3.0-rc.1", want: "0.3.0-rc.1"},
		{flag: "0.3.1", err: "not 0.3.0"},
		{flag: "0.3.01", err: "not 0.3.0"},
		{flag: "0.4.0-rc.1", err: "not 0.3.0"},
	} {
		got, err := sbomVersion(root, tt.flag)
		if got != tt.want || (err != nil) != (tt.err != "") || err != nil && !strings.Contains(err.Error(), tt.err) {
			t.Errorf("sbomVersion(%q) = %q, %v; want %q, %q", tt.flag, got, err, tt.want, tt.err)
		}
	}
}

// The musl builds (for Alpine Linux) link the same Go packages as the glibc
// builds of their architecture: the modules are listed once per Go
// platform, and the notices name each Go platform once.
func TestGoPlatforms(t *testing.T) {
	var musl int
	for _, p := range platforms {
		if p.Libc == "" {
			continue
		}
		if p.Libc != "musl" || p.GOOS != "linux" {
			t.Errorf("%s/%s: libc %q is not a Linux musl build", p.GOOS, p.GOARCH, p.Libc)
		}
		musl++
		twin := false
		for _, q := range platforms {
			if q.Libc == "" && q.GOOS == p.GOOS && q.GOARCH == p.GOARCH && q.CGO == p.CGO && reflect.DeepEqual(q.Tags, p.Tags) {
				twin = true
			}
		}
		if !twin {
			t.Errorf("%s/%s musl has no glibc build with the same cgo setting and tags", p.GOOS, p.GOARCH)
		}
	}
	if musl == 0 {
		t.Fatal("no musl platform: keep the list in sync with the musl builds of .github/workflows/release.yml")
	}
	got := goPlatforms()
	if len(got) != len(platforms)-musl {
		t.Fatalf("goPlatforms() = %v, want the %d platforms without the musl builds", got, len(platforms)-musl)
	}
	for _, p := range got {
		if p.Libc != "" {
			t.Errorf("goPlatforms() keeps the musl build %s/%s", p.GOOS, p.GOARCH)
		}
	}
}
