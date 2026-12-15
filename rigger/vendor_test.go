// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"bytes"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	rigger "github.com/bacanoo-io/norca/rigger"
)

// webSource is the git address of the module web of webTree, and webSlug
// the directory of its version 1.0.0 in a vendored stack.
const (
	webSource = "github.com/acme/rigger//modules/web"
	webSlug   = "github.com_acme_rigger__modules_web_1.0.0"
)

// webStack is a stack with the module web of a git source and the local
// module db.
const webStack = acmeRegistry + `
module "web" {
  source  = "` + webSource + `"
  version = "~> 1.0"
}

module "db" {
  source = "./modules/db"
  values = { size = var.size, password = "!generate:db" }
}
`

// vendored vendors the stack s of files with e.
func vendored(t *testing.T, e *rigger.Engine, files fstest.MapFS) rigger.VendoredStack {
	t.Helper()

	v, diags := e.VendorStack(t.Context(), files, "s")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	return v
}

// mapFS are files by path as a file system.
func mapFS(files map[string][]byte) fstest.MapFS {
	out := make(fstest.MapFS, len(files))
	for name, data := range files {
		out[name] = &fstest.MapFile{Data: data}
	}

	return out
}

// loadsOffline loads a vendored stack at the root of its files with an
// engine that fetches nothing, and validates it.
func loadsOffline(t *testing.T, files map[string][]byte) {
	t.Helper()

	e := engine(t)

	s, diags := e.LoadStack(t.Context(), mapFS(files), ".")
	if diags.HasErrors() {
		t.Fatalf("the vendored stack does not load without a fetcher: %v", diags)
	}

	if diags := e.ValidateStack(t.Context(), s, nil); diags.HasErrors() {
		t.Errorf("the vendored stack does not validate: %v", diags)
	}
}

// blockAttrs are the string attributes of the block of a type and a label
// of an HCL file; nil when it has no such block.
func blockAttrs(t *testing.T, src []byte, blockType, label string) map[string]string {
	t.Helper()

	file, diags := hclsyntax.ParseConfig(src, "stack.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		t.Fatalf("the body of the file is a %T", file.Body)
	}

	for _, b := range body.Blocks {
		if b.Type != blockType || len(b.Labels) != 1 || b.Labels[0] != label {
			continue
		}

		out := map[string]string{}

		for name, attr := range b.Body.Attributes {
			v, diags := attr.Expr.Value(nil)
			if !diags.HasErrors() && v.Type() == cty.String {
				out[name] = v.AsString()
			}
		}

		return out
	}

	return nil
}

func TestVendorStack_GitModule(t *testing.T) {
	t.Parallel()

	e := newSyncEngine(t, webTree())
	v := vendored(t, e, syncedFiles(t, e, stackFiles(webStack)))

	dir := "vendor/modules/" + webSlug

	if got, want := v.Files[dir+"/modules/web/"+metadataFile], webTree()["modules/web/"+metadataFile].Data; !bytes.Equal(got, want) {
		t.Errorf("%s/modules/web/%s = %q, want %q", dir, metadataFile, got, want)
	}

	if _, ok := v.Files["rigger.lock.hcl"]; ok {
		t.Error("the vendored stack has the lock file")
	}

	web := blockAttrs(t, v.Files["stack.hcl"], "module", "web")
	if want := "./" + dir + "/modules/web"; web["source"] != want {
		t.Errorf("source of the module web = %q, want %q", web["source"], want)
	}

	if version, ok := web["version"]; ok {
		t.Errorf("the module web keeps its version %q", version)
	}

	if db := blockAttrs(t, v.Files["stack.hcl"], "module", "db"); db["source"] != "./modules/db" {
		t.Errorf("source of the local module db = %q, want it unchanged", db["source"])
	}

	want := []rigger.VendoredSource{{Release: "web", Source: webSource, Version: publishedVersion, Dir: "./" + dir + "/modules/web", Kind: rigger.SourceGit}}
	sameVendored(t, v.Vendored, want)

	loadsOffline(t, v.Files)
}

// sameVendored checks the sources a vendoring reports against want, whose
// digests are left out: each must be a tree digest, and no source of the
// tests is signed.
func sameVendored(t *testing.T, got, want []rigger.VendoredSource) {
	t.Helper()

	stripped := make([]rigger.VendoredSource, 0, len(got))

	for _, src := range got {
		if !strings.HasPrefix(src.Digest, "sha256:") {
			t.Errorf("the digest of %s is %q, want a tree digest", src.Release, src.Digest)
		}

		src.Digest = ""
		stripped = append(stripped, src)
	}

	if !reflect.DeepEqual(stripped, want) {
		t.Errorf("Vendored = %+v, want %+v", stripped, want)
	}
}

// dataWithWeb is publishedData whose stack has the module web of a git
// source too, pinned by the lock file of the published stack.
func dataWithWeb(t *testing.T) fstest.MapFS {
	t.Helper()

	tree := publishedData()
	maps.Copy(tree, webTree())

	stack := string(tree["stacks/data/stack.hcl"].Data) + "\nmodule \"web\" {\n  source  = \"" + webSource + "\"\n  version = \"~> 1.0\"\n}\n"
	tree["stacks/data/stack.hcl"] = &fstest.MapFile{Data: []byte(stack)}

	_, lock, diags := newSyncEngine(t, tree).SyncStack(t.Context(), tree, "stacks/data", false)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	tree["stacks/data/rigger.lock.hcl"] = &fstest.MapFile{Data: lock}

	return tree
}

func TestVendorStack_Part(t *testing.T) {
	t.Parallel()

	e := newSyncEngine(t, dataWithWeb(t))
	v := vendored(t, e, syncedFiles(t, e, stackFiles(siteStack)))

	const (
		partName = "data"
		partDir  = "parts/" + partName + "/stacks/data"
	)

	part := blockAttrs(t, v.Files["stack.hcl"], "part", partName)
	if part["source"] != "./"+partDir {
		t.Errorf("source of the part data = %q, want %q", part["source"], "./"+partDir)
	}

	if version, ok := part["version"]; ok {
		t.Errorf("the part data keeps its version %q", version)
	}

	// The part carries its own modules: the local db as published, and the
	// module web of a source in modules/vendor/ of its stack directory.
	moduleDir := "modules/vendor/" + webSlug + "/modules/web"

	for _, name := range []string{partDir + "/stack.hcl", partDir + "/modules/db/" + metadataFile, partDir + "/" + moduleDir + "/" + metadataFile} {
		if _, ok := v.Files[name]; !ok {
			t.Errorf("the vendored stack has no %s", name)
		}
	}

	web := blockAttrs(t, v.Files[partDir+"/stack.hcl"], "module", "web")
	if web["source"] != "./"+moduleDir {
		t.Errorf("source of the module web of the part = %q, want %q", web["source"], "./"+moduleDir)
	}

	if version, ok := web["version"]; ok {
		t.Errorf("the module web of the part keeps its version %q", version)
	}

	for name := range v.Files {
		if strings.HasPrefix(name, "vendor/") || strings.HasSuffix(name, "rigger.lock.hcl") {
			t.Errorf("the vendored stack has %s", name)
		}
	}

	want := []rigger.VendoredSource{
		{Release: partName, Part: true, Source: "acme/data", Version: publishedVersion, Dir: "./" + partDir, Kind: rigger.SourcePublished},
		{Release: "data-web", Source: webSource, Version: publishedVersion, Dir: "./" + moduleDir, Kind: rigger.SourceGit},
	}
	sameVendored(t, v.Vendored, want)

	loadsOffline(t, v.Files)
}

func TestVendorStack_Idempotent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		stack string
		tree  func(t *testing.T) fstest.MapFS
	}{
		{name: "module of a source", stack: webStack, tree: func(*testing.T) fstest.MapFS { return webTree() }},
		{name: "published part", stack: siteStack, tree: dataWithWeb},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			e := newSyncEngine(t, tt.tree(t))

			first := vendored(t, e, syncedFiles(t, e, stackFiles(tt.stack)))
			if len(first.Vendored) == 0 {
				t.Fatal("the first vendoring vendored nothing")
			}

			again, diags := engine(t).VendorStack(t.Context(), mapFS(first.Files), ".")
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if !maps.EqualFunc(again.Files, first.Files, bytes.Equal) {
				t.Errorf("the files vendored again differ:\n%v\nwant\n%v", slices.Sorted(maps.Keys(again.Files)), slices.Sorted(maps.Keys(first.Files)))
			}

			if len(again.Vendored) != 0 {
				t.Errorf("vendored again: %+v, want nothing", again.Vendored)
			}
		})
	}
}

func TestVendorStack_HiddenFilesLeftOut(t *testing.T) {
	t.Parallel()

	e := newSyncEngine(t, webTree())
	files := syncedFiles(t, e, stackFiles(webStack))
	files["s/.rigger/generated.json"] = &fstest.MapFile{Data: []byte(`{"db":"secret"}`)}
	files["s/.env"] = &fstest.MapFile{Data: []byte("TOKEN=secret\n")}

	v := vendored(t, e, files)
	if _, ok := v.Files["stack.hcl"]; !ok {
		t.Fatal("the vendored stack has no stack.hcl")
	}

	for name := range v.Files {
		if strings.HasPrefix(name, ".") || strings.Contains(name, "/.") {
			t.Errorf("the vendored stack has the hidden file %s", name)
		}
	}
}

func TestVendorStack_NotSynced(t *testing.T) {
	t.Parallel()

	v, diags := newSyncEngine(t, webTree()).VendorStack(t.Context(), stackFiles(webStack), "s")
	if !strings.Contains(diags.Error(), "Not in the lock file") {
		t.Errorf("diagnostics = %q, want Not in the lock file", diags.Error())
	}

	if v.Files != nil {
		t.Errorf("files of a stack that was not vendored: %v", slices.Sorted(maps.Keys(v.Files)))
	}
}

// A file of the stack directory where vendoring would write another content,
// as a stale vendor/ of an earlier version, is refused, not overwritten.
func TestVendorStack_FileClash(t *testing.T) {
	t.Parallel()

	e := newSyncEngine(t, webTree())
	files := syncedFiles(t, e, stackFiles(webStack))

	stale := "s/vendor/modules/" + webSlug + "/modules/web/" + metadataFile
	files[stale] = &fstest.MapFile{Data: []byte("module {\n  name    = \"web\"\n  version = \"0.9.0\"\n}\n")}

	v, diags := e.VendorStack(t.Context(), files, "s")
	if !strings.Contains(diags.Error(), "vendor/modules/"+webSlug+"/modules/web/"+metadataFile) {
		t.Errorf("diagnostics = %q, want the clash on %s", diags.Error(), stale)
	}

	if v.Files != nil {
		t.Errorf("files of a stack that was not vendored: %v", slices.Sorted(maps.Keys(v.Files)))
	}
}

// A file the stack directory has with the same content as vendoring writes,
// as a vendor/ of the same version, is no clash.
func TestVendorStack_SameFile(t *testing.T) {
	t.Parallel()

	e := newSyncEngine(t, webTree())
	files := syncedFiles(t, e, stackFiles(webStack))
	files["s/vendor/modules/"+webSlug+"/modules/web/"+metadataFile] = webTree()["modules/web/"+metadataFile]

	vendored(t, e, files)
}

// A stack with a metadata.hcl is a published stack, not a configuration
// package: vendoring it is refused, as its modules of sources could not
// lie in its modules/.
func TestVendorStack_PublishedStackRefused(t *testing.T) {
	t.Parallel()

	e := newSyncEngine(t, webTree())
	files := syncedFiles(t, e, stackFiles(webStack))
	files["s/"+metadataFile] = &fstest.MapFile{Data: []byte("stack {\n  name    = \"site\"\n  version = \"1.0.0\"\n}\n")}

	v, diags := e.VendorStack(t.Context(), files, "s")
	if !strings.Contains(diags.Error(), "Published stack") {
		t.Errorf("diagnostics = %q, want Published stack", diags.Error())
	}

	if v.Files != nil {
		t.Errorf("files of a stack that was not vendored: %v", slices.Sorted(maps.Keys(v.Files)))
	}
}

// A module or a part of the stack outside its directory can't be carried by
// the files of the directory.
func TestVendorStack_OutsideTheStack(t *testing.T) {
	t.Parallel()

	files := stackFiles(acmeRegistry + "\nmodule \"db\" {\n  source = \"../shared/db\"\n  values = { size = 1, password = \"!generate:db\" }\n}\n")
	for name, f := range stackFiles("") {
		if rest, ok := strings.CutPrefix(name, "s/modules/db/"); ok {
			files["shared/db/"+rest] = f
		}
	}

	_, diags := engine(t).VendorStack(t.Context(), files, "s")
	if !strings.Contains(diags.Error(), "Outside the stack directory") {
		t.Errorf("diagnostics = %q, want Outside the stack directory", diags.Error())
	}
}

// Two sources whose directory names in a vendored stack are the same, as
// every character a name does not take becomes the same one, are not merged
// into one directory: the stack is refused, with both sources named.
func TestVendorStack_SourcesOfOneDirectory(t *testing.T) {
	t.Parallel()

	const (
		nested = "gitlab.com/acme/rig/ger//modules/web"
		flat   = "gitlab.com/acme/rig_ger//modules/web"
		dir    = "vendor/modules/gitlab.com_acme_rig_ger__modules_web_1.0.0"
	)

	module := func(name, source string) string {
		return "\nmodule \"" + name + "\" {\n  source  = \"" + source + "\"\n  version = \"~> 1.0\"\n}\n"
	}

	e := newSyncEngine(t, webTree())
	files := syncedFiles(t, e, stackFiles(acmeRegistry+module("nested", nested)+module("flat", flat)))

	v, diags := e.VendorStack(t.Context(), files, "s")
	if !diags.HasErrors() {
		t.Fatalf("vendored two sources into %v, want the stack refused", slices.Sorted(maps.Keys(v.Files)))
	}

	for _, want := range []string{nested, flat, dir} {
		if !strings.Contains(diags.Error(), want) {
			t.Errorf("diagnostics = %q, want %s named", diags.Error(), want)
		}
	}

	if v.Files != nil {
		t.Errorf("files of a stack that was not vendored: %v", slices.Sorted(maps.Keys(v.Files)))
	}
}
