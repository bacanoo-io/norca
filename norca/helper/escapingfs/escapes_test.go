// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package escapingfs

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func write(t *testing.T, file, data string) {
	err := os.WriteFile(file, []byte(data), 0600)
	require.NoError(t, err)
}

func Test_PathEscapesAllocViaRelative(t *testing.T) {
	for _, test := range []struct {
		prefix string
		path   string
		exp    bool
	}{
		// directly under alloc-dir/alloc-id/
		{prefix: "", path: "", exp: false},
		{prefix: "", path: "/foo", exp: false},
		{prefix: "", path: "./", exp: false},
		{prefix: "", path: "../", exp: true}, // at alloc-id/

		// under alloc-dir/alloc-id/<foo>/
		{prefix: "foo", path: "", exp: false},
		{prefix: "foo", path: "/foo", exp: false},
		{prefix: "foo", path: "../", exp: false},   // at foo/
		{prefix: "foo", path: "../../", exp: true}, // at alloc-id/

		// under alloc-dir/alloc-id/foo/bar/
		{prefix: "foo/bar", path: "", exp: false},
		{prefix: "foo/bar", path: "/foo", exp: false},
		{prefix: "foo/bar", path: "../", exp: false},      // at bar/
		{prefix: "foo/bar", path: "../../", exp: false},   // at foo/
		{prefix: "foo/bar", path: "../../../", exp: true}, // at alloc-id/
	} {
		result, err := PathEscapesAllocViaRelative(test.prefix, test.path)
		require.NoError(t, err)
		require.Equal(t, test.exp, result)
	}
}

func Test_pathEscapesBaseViaSymlink(t *testing.T) {
	t.Run("symlink-escape", func(t *testing.T) {
		dir := t.TempDir()

		// link from dir/link
		link := filepath.Join(dir, "link")

		// link to /tmp
		target := filepath.Clean("/tmp")
		err := os.Symlink(target, link)
		require.NoError(t, err)

		escape, err := pathEscapesBaseViaSymlink(dir, link)
		require.NoError(t, err)
		require.True(t, escape)
	})

	t.Run("symlink-noescape", func(t *testing.T) {
		dir := t.TempDir()

		// create a file within dir
		target := filepath.Join(dir, "foo")
		write(t, target, "hi")

		// link to file within dir
		link := filepath.Join(dir, "link")
		err := os.Symlink(target, link)
		require.NoError(t, err)

		// link to file within dir does not escape dir
		escape, err := pathEscapesBaseViaSymlink(dir, link)
		require.NoError(t, err)
		require.False(t, escape)
	})
}

func Test_PathEscapesAllocDir(t *testing.T) {

	t.Run("no-escape-root", func(t *testing.T) {
		dir := t.TempDir()

		escape, err := PathEscapesAllocDir(dir, "", "/")
		require.NoError(t, err)
		require.False(t, escape)
	})

	t.Run("no-escape", func(t *testing.T) {
		dir := t.TempDir()

		write(t, filepath.Join(dir, "foo"), "hi")

		escape, err := PathEscapesAllocDir(dir, "", "/foo")
		require.NoError(t, err)
		require.False(t, escape)
	})

	t.Run("no-escape-no-exist", func(t *testing.T) {
		dir := t.TempDir()

		escape, err := PathEscapesAllocDir(dir, "", "/no-exist")
		require.NoError(t, err)
		require.False(t, escape)
	})

	t.Run("symlink-escape", func(t *testing.T) {
		dir := t.TempDir()

		// link from dir/link
		link := filepath.Join(dir, "link")

		// link to /tmp
		target := filepath.Clean("/tmp")
		err := os.Symlink(target, link)
		require.NoError(t, err)

		escape, err := PathEscapesAllocDir(dir, "", "/link")
		require.NoError(t, err)
		require.True(t, escape)
	})

	t.Run("relative-escape", func(t *testing.T) {
		dir := t.TempDir()

		escape, err := PathEscapesAllocDir(dir, "", "../../foo")
		require.NoError(t, err)
		require.True(t, escape)
	})

	t.Run("relative-escape-prefix", func(t *testing.T) {
		dir := t.TempDir()

		escape, err := PathEscapesAllocDir(dir, "/foo/bar", "../../../foo")
		require.NoError(t, err)
		require.True(t, escape)
	})
}

func TestPathEscapesSandbox(t *testing.T) {
	cases := []struct {
		name     string
		path     string
		dir      string
		expected bool
	}{
		{
			// this is the ${NORCA_SECRETS_DIR} case
			name:     "ok joined absolute path inside sandbox",
			path:     filepath.Join("/alloc", "/secrets"),
			dir:      "/alloc",
			expected: false,
		},
		{
			name:     "fail unjoined absolute path outside sandbox",
			path:     "/secrets",
			dir:      "/alloc",
			expected: true,
		},
		{
			name:     "ok joined relative path inside sandbox",
			path:     filepath.Join("/alloc", "./safe"),
			dir:      "/alloc",
			expected: false,
		},
		{
			name:     "fail unjoined relative path outside sandbox",
			path:     "./safe",
			dir:      "/alloc",
			expected: true,
		},
		{
			name:     "ok relative path traversal constrained to sandbox",
			path:     filepath.Join("/alloc", "../../alloc/safe"),
			dir:      "/alloc",
			expected: false,
		},
		{
			name:     "ok unjoined absolute path traversal constrained to sandbox",
			path:     filepath.Join("/alloc", "/../alloc/safe"),
			dir:      "/alloc",
			expected: false,
		},
		{
			name:     "ok unjoined absolute path traversal constrained to sandbox",
			path:     "/../alloc/safe",
			dir:      "/alloc",
			expected: false,
		},
		{
			name:     "fail joined relative path traverses outside sandbox",
			path:     filepath.Join("/alloc", "../../../unsafe"),
			dir:      "/alloc",
			expected: true,
		},
		{
			name:     "fail unjoined relative path traverses outside sandbox",
			path:     "../../../unsafe",
			dir:      "/alloc",
			expected: true,
		},
		{
			name:     "fail joined absolute path tries to transverse outside sandbox",
			path:     filepath.Join("/alloc", "/alloc/../../unsafe"),
			dir:      "/alloc",
			expected: true,
		},
		{
			name:     "fail unjoined absolute path tries to transverse outside sandbox",
			path:     "/alloc/../../unsafe",
			dir:      "/alloc",
			expected: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caseMsg := fmt.Sprintf("path: %v\ndir: %v", tc.path, tc.dir)
			escapes := PathEscapesSandbox(tc.dir, tc.path)
			require.Equal(t, tc.expected, escapes, caseMsg)
		})
	}
}

// A link counts as escaping wherever it leads outside of the directory, and not
// only when it leads to a parent of it.
func TestPathEscapesAllocDir_Links(t *testing.T) {
	root := t.TempDir()
	base, other := filepath.Join(root, "alloc"), filepath.Join(root, "other")
	for _, dir := range []string{filepath.Join(base, "sub"), other} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	write(t, filepath.Join(other, "f"), "x")
	write(t, filepath.Join(base, "sub", "f"), "x")
	write(t, filepath.Join(base, "..data"), "x")
	for name, target := range map[string]string{
		"sibling":     other,
		"relative":    filepath.Join("..", "other"),
		"file":        filepath.Join(other, "f"),
		"parent":      root,
		"self":        ".",
		"inside":      "sub",
		"insideAbs":   filepath.Join(base, "sub"),
		"dotdot":      "..data",
		"viaSiblings": filepath.Join("..", "other", "..", "alloc", "sub"),
	} {
		if err := os.Symlink(target, filepath.Join(base, name)); err != nil {
			t.Skipf("no symbolic links here: %v", err)
		}
	}
	// the operator may reach the base through a link
	linked := filepath.Join(root, "linked")
	require.NoError(t, os.Symlink(base, linked))

	for _, dir := range []string{base, linked} {
		for path, exp := range map[string]bool{
			"sibling": true, "sibling/f": true, "sibling/missing": true, "relative/f": true,
			"file": true, "parent": true, "parent/other/f": true,
			"": false, "sub": false, "sub/f": false, "sub/missing": false, "..data": false,
			"self": false, "self/sub/f": false, "inside/f": false, "insideAbs/f": false,
			"dotdot": false, "viaSiblings/f": false, "missing/x": false,
		} {
			escapes, err := PathEscapesAllocDir(dir, "", path)
			require.NoError(t, err, path)
			require.Equal(t, exp, escapes, "%s in %s", path, dir)
		}
	}
}

// A name that starts with two dots is an ordinary name.
func TestPathEscapes_DotDotName(t *testing.T) {
	for path, exp := range map[string]bool{
		"..data": false, "..data/x": false, "...": false, "..": true, "../x": true,
	} {
		escapes, err := PathEscapesAllocViaRelative("", path)
		require.NoError(t, err)
		require.Equal(t, exp, escapes, path)
		require.Equal(t, exp, PathEscapesSandbox("/a", filepath.Join("/a", path)), path)
	}
}

// Every name gives one element of its own, and the names of the same element come back.
func TestPathElement(t *testing.T) {
	for name, exp := range map[string]string{
		"data": "data", "vol[0]": "vol[0]", "..data": "..data", "a b": "a b",
		"group/data": "group%2Fdata", "/data/": "%2Fdata%2F", `a\b`: "a%5Cb",
		"100%": "100%25", "group%2Fdata": "group%252Fdata",
		".": "%2E", "..": "%2E%2E", "../b/data": "..%2Fb%2Fdata",
	} {
		element := PathElement(name)
		require.Equal(t, exp, element)
		require.Equal(t, filepath.Join("base", element), filepath.Join("base", "x", "..", element))
		require.Equal(t, "base", filepath.Dir(filepath.Join("base", element)))
		back, err := FromPathElement(element)
		require.NoError(t, err)
		require.Equal(t, name, back)
	}
}
