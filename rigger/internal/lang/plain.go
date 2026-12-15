// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package lang

import (
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/rigger/module"
)

// ResourceFile is a plain file of a stack or of a part: a job or resource
// file in the directory of the stack itself, as a module holds one. It holds
// one object, named by the file.
type ResourceFile struct {
	// Path is the path of the file in the directory of the stack.
	Path string
	Resource
}

// dataDir holds the files file() and templatefile() read.
const dataDir = "files"

// decodePlain decodes a file of the directory of the stack that is none of
// its own files: a plain file of a kind a module holds, by its extension,
// named as the workbook names its files (lower case, one object per file,
// the file names the object). Any other file is an unknown file.
func (s *Stack) decodePlain(p string, file *hcl.File) hcl.Diagnostics {
	kind, rt, name := Classify(p)
	if kind != FileResource || strings.Contains(p, "/") {
		return s.plainNameDiags(p)
	}

	header := hcl.BlockHeaderSchema{Type: rt.Block, LabelNames: []string{labelName}}
	if rt.Unlabelled {
		header.LabelNames = nil
	}

	content, diags := file.Body.Content(&hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{header}})
	if diags.HasErrors() {
		return diags
	}

	if n := len(content.Blocks); n != 1 {
		return append(diags, errorAt(file.Body.MissingItemRange(), "One object per file",
			fmt.Sprintf("%s: a plain file holds one object; this one holds %d", p, n)))
	}

	b := content.Blocks[0]

	// The kinds that exist once in a region have no label, and a key of the
	// Consul KV is its label: neither is the name of the file.
	if !rt.Unlabelled && !rt.KeyLabel && b.Labels[0] != name {
		return append(diags, errorAt(b.LabelRanges[0], "Label and file name differ",
			fmt.Sprintf("%s: the block is labelled %q; the name of the object is that of its file, %q", p, b.Labels[0], name)))
	}

	s.Files = append(s.Files, &ResourceFile{Path: p, Type: rt, Name: name, Block: b})

	return diags
}

// plainNameDiags is the error of a file of the directory of the stack that
// is no plain file: one whose extension names a kind is refused for its
// name, any other is an unknown file.
func (s *Stack) plainNameDiags(p string) hcl.Diagnostics {
	_, stem, known := resourceFile(path.Base(p))
	if !known || strings.Contains(p, "/") {
		return unknownStackFile(p)
	}

	return hcl.Diagnostics{{
		Severity: hcl.DiagError, Summary: "Invalid object name",
		Detail: fmt.Sprintf("%s: the name of the object %q: lower case letters, digits, - and _, "+
			"starting with a letter or digit, at most 63 characters", p, stem),
	}}
}

// plainRelease is the release of the plain files of the stack: no block of
// stack.hcl, its module made of the files, without variables, outputs or
// children; nil for a stack without plain files. Its name is the evaluation's
// (eval.StackPlainRelease, eval.PartPlainRelease): the name of the stack, or
// the label of the part the stack is taken as; parts of one source share
// the stack.
func (s *Stack) plainRelease() *StackRelease {
	if len(s.Files) == 0 {
		return nil
	}

	names := make(map[string]bool, len(s.Files))
	m := &Module{
		Metadata: module.Metadata{Name: s.Rigger.Name},
		Sources:  map[string][]byte{},
		FS:       plainFS{fsys: s.FS, files: names},
		Root:     s.Root,
		Dir:      s.Dir,
	}

	for _, f := range s.Files {
		names[f.Path] = true
		m.Sources[f.Path] = s.Sources[f.Path]
		m.Resources = append(m.Resources, &f.Resource)
	}

	// The block of the first file stands for the release in diagnostics.
	return &StackRelease{Name: s.Rigger.Name, Source: ".", Plain: true, Block: s.Files[0].Block, Module: m}
}

// plainFS is the files of the release of the plain files of a stack: the
// plain files and files/, which file() and templatefile() of a plain file
// read. The digest of the release covers these alone, so that a change of a
// module of the stack leaves the release as it is.
type plainFS struct {
	fsys fs.FS
	// files are the names of the plain files.
	files map[string]bool
}

// has reports whether the name is one of the files of the release.
func (p plainFS) has(name string) bool {
	return name == "." || p.files[name] || name == dataDir || strings.HasPrefix(name, dataDir+"/")
}

// Open opens a file of the release.
func (p plainFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) || !p.has(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}

	f, err := p.fsys.Open(name)
	if err != nil || name != "." {
		return f, err
	}

	entries, err := p.ReadDir(".")
	if err != nil {
		_ = f.Close() // read only

		return nil, err
	}

	return &plainRoot{File: f, entries: entries}, nil
}

// ReadDir lists a directory of the release: in its root, the plain files and
// files/.
func (p plainFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if !fs.ValidPath(name) || !p.has(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}

	entries, err := fs.ReadDir(p.fsys, name)
	if err != nil || name != "." {
		return entries, err
	}

	return slices.DeleteFunc(entries, func(e fs.DirEntry) bool { return !p.has(e.Name()) }), nil
}

// plainRoot is the root directory of a plainFS, open: it lists the files of
// the release alone.
type plainRoot struct {
	fs.File

	entries []fs.DirEntry
}

// ReadDir reads the entries of the root as fs.ReadDirFile does.
func (r *plainRoot) ReadDir(n int) ([]fs.DirEntry, error) {
	if n <= 0 {
		out := r.entries
		r.entries = nil

		return out, nil
	}

	if len(r.entries) == 0 {
		return nil, io.EOF
	}

	n = min(n, len(r.entries))
	out := r.entries[:n]
	r.entries = r.entries[n:]

	return out, nil
}
