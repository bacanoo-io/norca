// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bundle_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/bundle"
)

// webBundle is a bundle of a module web and the module itself.
func webBundle(t *testing.T) ([]byte, rigger.SourcedModule) {
	t.Helper()

	root := fstest.MapFS{
		"modules/web/metadata.hcl": {Data: []byte("module {}\n")},
		"modules/web/README.md":    {Data: []byte("# web\n")},
	}
	mod := rigger.SourcedModule{
		Source: "acme/web", Version: moduleVersion, Commit: commit, Path: webModulePath,
		Digest: "sha256:x", Dirs: []string{webModulePath}, Root: root,
	}

	var buf bytes.Buffer
	if err := bundle.Write(&buf, "shop", []rigger.SourcedModule{mod}); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes(), mod
}

// A bundle is unpacked into a directory entry by entry, not held in
// memory, and the tree of a module is made of what was unpacked.
func TestUnpack(t *testing.T) {
	t.Parallel()

	data, mod := webBundle(t)
	dir := filepath.Join(t.TempDir(), "unpacked")

	m, err := bundle.Unpack(bytes.NewReader(data), dir, bundle.DefaultMaxBytes)
	if err != nil {
		t.Fatal(err)
	}

	if m.Stack != "shop" || len(m.Modules) != 1 || m.Modules[0].Digest != mod.Digest {
		t.Errorf("Unpack() = %+v", m)
	}

	tree := filepath.Join(t.TempDir(), "tree")
	if err := bundle.ModuleTree(dir, m.Modules[0], tree); err != nil {
		t.Fatal(err)
	}

	if got, err := os.ReadFile(filepath.Join(tree, "modules", "web", "README.md")); err != nil || string(got) != "# web\n" {
		t.Errorf("the tree of the module has %q, %v", got, err)
	}

	if got, err := bundle.ReadManifest(bytes.NewReader(data)); err != nil || got.Stack != "shop" || len(got.Modules) != 1 {
		t.Errorf("ReadManifest() = %+v, %v", got, err)
	}
}

// The bounds of Read hold for Unpack: of all that is unpacked, of one file,
// and of the trees the manifest names again and again.
func TestUnpack_Bounds(t *testing.T) {
	t.Parallel()

	data, _ := webBundle(t)

	if _, err := bundle.Unpack(bytes.NewReader(data), t.TempDir(), 16); !errors.Is(err, bundle.ErrTooLarge) {
		t.Errorf("Unpack() past its bound = %v, want ErrTooLarge", err)
	}

	mods := make([]rigger.SourcedModule, 100)
	for i := range mods {
		mods[i] = rigger.SourcedModule{Source: "acme/x", Version: moduleVersion, Commit: commit, Dirs: []string{treeDir}}
	}

	repeated := craftBundle(t, mods, make([]byte, 64<<10))
	if _, err := bundle.Unpack(bytes.NewReader(repeated), t.TempDir(), 1<<20); !errors.Is(err, bundle.ErrTooLarge) {
		t.Errorf("Unpack() of one tree named 100 times = %v, want ErrTooLarge", err)
	}

	if _, err := bundle.Unpack(bytes.NewReader([]byte("not a bundle")), t.TempDir(), 1<<20); !errors.Is(err, bundle.ErrBundle) {
		t.Errorf("Unpack() of something else = %v, want ErrBundle", err)
	}
}
