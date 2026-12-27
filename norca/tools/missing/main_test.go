// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/shoenig/test/must"
)

func Test_isCoveredOne(t *testing.T) {
	try := func(p string, exp bool) {
		result := isCoveredOne(p, "foo/bar")
		must.Eq(t, exp, result)
	}
	try("baz", false)
	try("foo", false)
	try("foo/bar/baz", false)
	try("foo/bar", true)
	try("foo/bar/...", true)
	try("foo/...", true)
	try("abc/...", false)
	// go test ./foo/ba/... does not run foo/bar
	try("foo/ba/...", false)
	try("fo/...", false)
}

func TestRunGroups(t *testing.T) {
	manifest := Manifest{
		"client": {"client", "client/allocrunner/..."},
		"quick":  {"acl/..."},
		"empty":  {},
	}

	var out bytes.Buffer
	must.NoError(t, runGroups(&out, manifest, []string{"quick", "client"}))
	must.Eq(t, "./acl/... ./client ./client/allocrunner/...", out.String())

	// A caller that gets no packages runs the tests of nothing: the error is
	// all it sees, so nothing of the other groups is printed either.
	for _, group := range []string{"qiuck", "empty", ""} {
		out.Reset()
		must.ErrorContains(t, runGroups(&out, manifest, []string{"quick", group}), "group")
		must.Eq(t, "", out.String())
	}
}

func TestInCode(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{
		"go.mod",
		"main_test.go",
		"client/consul/consul.go",
		"client/consul/consul_test.go",
		"client/consulcompat/compat_test.go",
		"client/notests/a.go",
		"client/consul/testdata/src/a/a_test.go",
		"jobspec2/go.mod",
		"jobspec2/parse/parse_test.go",
		"ui/node_modules/x/x_test.go",
	} {
		path := filepath.Join(root, filepath.FromSlash(f))
		must.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		must.NoError(t, os.WriteFile(path, nil, 0o644))
	}

	pkgs, err := inCode(root)
	must.NoError(t, err)
	must.Eq(t, []string{".", "client/consul", "client/consulcompat"}, pkgs)

	_, err = inCode(filepath.Join(root, "none"))
	must.Error(t, err)
}
