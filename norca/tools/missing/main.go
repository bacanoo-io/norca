// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hashicorp/go-set"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "FAIL: %s\n", err)
		os.Exit(1)
	}
}

// Manifest represents groupings of packages for testing
// see: ci/test-core.json
type Manifest map[string][]string

func (m Manifest) covers(pkg string) bool {
	for _, list := range m {
		if isCovered(list, pkg) {
			return true
		}
	}
	return false
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: filename [group...]")
	}

	f, err := os.Open(args[0])
	if err != nil {
		return err
	}
	defer func() {
		_ = f.Close()
	}()

	manifest, err := getManifest(f)
	if err != nil {
		return err
	}

	if groups := args[1:]; len(groups) > 0 {
		return runGroups(os.Stdout, manifest, groups)
	}
	return runVerify(manifest)
}

func runVerify(manifest Manifest) error {
	packages, err := inCode(".")
	if err != nil {
		return err
	}

	var isMissing []string
	for _, pkg := range packages {
		if !manifest.covers(pkg) {
			isMissing = append(isMissing, pkg)
		}
	}

	sort.Strings(isMissing)
	for _, pkg := range isMissing {
		_, _ = fmt.Fprintf(os.Stderr, "missing: %s\n", pkg)
	}

	if len(isMissing) > 0 {
		return fmt.Errorf("detected %d packages not tested", len(isMissing))
	}

	return nil
}

// runGroups prints the packages of the groups for the command line of go
// test. A group without a package is an error: go test without a package
// tests the one of the working directory, and passes.
func runGroups(w io.Writer, manifest Manifest, names []string) error {
	var list []string
	for _, name := range names {
		if len(manifest[name]) == 0 {
			known := make([]string, 0, len(manifest))
			for k := range manifest {
				known = append(known, k)
			}
			sort.Strings(known)
			return fmt.Errorf("no packages in the group %q; the groups are %s", name, strings.Join(known, ", "))
		}
		for _, p := range manifest[name] {
			list = append(list, "./"+p)
		}
	}
	_, err := fmt.Fprint(w, strings.Join(list, " "))
	return err
}

// isCovered returns true if pkg is tested by directory in manifest.
func isCovered(coverage []string, pkg string) bool {
	for _, p := range coverage {
		if isCoveredOne(p, pkg) {
			return true
		}
	}
	return false
}

// isCoveredOne returns true if p covers pkg.
//
// p may be a complete path, or a prefix ending with recursive '...'
func isCoveredOne(p string, pkg string) bool {
	if dir, ok := strings.CutSuffix(p, "/..."); ok {
		return isBelow(dir, pkg)
	}
	return p == pkg
}

// isBelow returns true if pkg is dir or a directory below it.
func isBelow(dir, pkg string) bool {
	return pkg == dir || strings.HasPrefix(pkg, dir+"/")
}

func getManifest(r io.Reader) (Manifest, error) {
	m := make(Manifest)
	if err := json.NewDecoder(r).Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

// inCode returns the packages of the module at root that have tests, as paths
// relative to root with forward slashes. A directory with a go.mod is a module
// of its own, which "go test" of this one does not reach.
func inCode(root string) ([]string, error) {
	pkgs := set.NewTreeSet[string, set.Compare[string]](set.Cmp[string])

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)

		if !d.IsDir() {
			if strings.HasSuffix(d.Name(), "_test.go") {
				pkgs.Insert(pathpkg.Dir(rel))
			}
			return nil
		}
		if rel == "." {
			return nil
		}
		if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
			return fs.SkipDir
		}
		if d.Name() == "testdata" || d.Name() == "node_modules" {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return pkgs.Slice(), nil
}
