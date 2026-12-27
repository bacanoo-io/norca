// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package escapingfs

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// PathEscapesAllocViaRelative returns if the given path escapes the allocation
// directory using relative paths.
//
// Only for use in server-side validation, where the real filesystem is not available.
// For client-side validation use PathEscapesAllocDir, which includes symlink validation
// as well.
//
// The prefix is joined to the path (e.g. "task/local"), and this function
// checks if path escapes the alloc dir, NOT the prefix directory within the alloc dir.
// With prefix="task/local", it will return false for "../secret", but
// true for "../../../../../../root" path; only the latter escapes the alloc dir.
func PathEscapesAllocViaRelative(prefix, path string) (bool, error) {
	// Verify the destination does not escape the task's directory. The "alloc-dir"
	// and "alloc-id" here are just placeholders; on a real filesystem they will
	// have different names. The names are not important, but rather the number of levels
	// in the path they represent.
	alloc, err := filepath.Abs(filepath.Join("/", "alloc-dir/", "alloc-id/"))
	if err != nil {
		return false, err
	}
	abs, err := filepath.Abs(filepath.Join(alloc, prefix, path))
	if err != nil {
		return false, err
	}
	rel, err := filepath.Rel(alloc, abs)
	if err != nil {
		return false, err
	}

	return leadsOut(rel), nil
}

// leadsOut returns whether the relative path rel, as filepath.Rel makes it, leads
// out of the directory it starts from. A name that only starts with two dots, such
// as ..data, doesn't (Norca).
func leadsOut(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// pathEscapesBaseViaSymlink returns if path escapes dir, taking into account evaluation
// of symlinks.
//
// Both paths are resolved (Norca): the base itself may be reached through a link, and
// a link inside may lead to any place, not only to a parent of the base. When full does
// not exist, the answer is that for the part of it that does, with the error of full.
//
// The base directory must be an absolute path.
func pathEscapesBaseViaSymlink(base, full string) (bool, error) {
	resolvedBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return false, err
	}
	resolveSym, err := filepath.EvalSymlinks(full)
	if errors.Is(err, os.ErrNotExist) {
		// The base exists, so this ends there at the latest.
		if parent := filepath.Dir(full); full != base && parent != full {
			escapes, _ := pathEscapesBaseViaSymlink(base, parent)
			return escapes, err
		}
	}
	if err != nil {
		return false, err
	}

	rel, err := filepath.Rel(resolvedBase, resolveSym)
	return err != nil || leadsOut(rel), nil
}

// PathEscapesAllocDir returns true if base/prefix/path escapes the given base directory.
//
// Escaping a directory can be done with relative paths (e.g. ../../ etc.) or by
// using symlinks. This checks both methods.
//
// The base directory must be an absolute path.
func PathEscapesAllocDir(base, prefix, path string) (bool, error) {
	full := filepath.Join(base, prefix, path)

	// If base is not an absolute path, the caller passed in the wrong thing.
	if !filepath.IsAbs(base) {
		return false, errors.New("alloc dir must be absolute")
	}

	// Check path does not escape the alloc dir using relative paths.
	if escapes, err := PathEscapesAllocViaRelative(prefix, path); err != nil {
		return false, err
	} else if escapes {
		return true, nil
	}

	// Check path does not escape the alloc dir using symlinks.
	if escapes, err := pathEscapesBaseViaSymlink(base, full); err != nil {
		if escapes {
			return true, nil
		}
		if os.IsNotExist(err) {
			// Treat non-existent files as non-errors; perhaps not ideal but we
			// have existing features (log-follow) that depend on this. Still safe,
			// because we do the symlink check on every ReadAt call also.
			return false, nil
		}
		return false, err
	} else if escapes {
		return true, nil
	}

	return false, nil
}

// PathEscapesSandbox returns whether previously cleaned path inside the
// sandbox directory (typically this will be the allocation directory)
// escapes.
func PathEscapesSandbox(sandboxDir, path string) bool {
	rel, err := filepath.Rel(sandboxDir, path)
	if err != nil {
		return true
	}
	return leadsOut(rel)
}

// EnsurePath is used to make sure a path exists
func EnsurePath(path string, dir bool) error {
	if !dir {
		path = filepath.Dir(path)
	}
	return os.MkdirAll(path, 0755)
}

var escapePathElement = strings.NewReplacer("%", "%25", "/", "%2F", `\`, "%5C")

// PathElement returns name as one element of a path, for a name that a user chose. An
// element is never one of the names that lead elsewhere, and different names have
// different elements. FromPathElement turns it back.
func PathElement(name string) string {
	switch name {
	case ".":
		return "%2E"
	case "..":
		return "%2E%2E"
	}
	return escapePathElement.Replace(name)
}

// FromPathElement returns the name that PathElement made element from.
func FromPathElement(element string) (string, error) {
	return url.PathUnescape(element)
}
