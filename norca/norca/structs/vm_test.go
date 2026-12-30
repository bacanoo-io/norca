// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func testVMStoreSpec() *VMStoreSpec {
	return &VMStoreSpec{
		Use:        "images",
		Type:       "https",
		Namespaces: []string{"prod", "ci"},
		Image: map[string]*VMStoreImage{
			"debian-13": {
				URL:      "https://images.example.com/debian-13.qcow2",
				Checksum: "sha256:" + strings.Repeat("0a", 32),
			},
		},
	}
}

func TestVMStoreSpec_Validate(t *testing.T) {
	ci.Parallel(t)

	image := func(change func(img *VMStoreImage)) func(*VMStoreSpec) {
		return func(s *VMStoreSpec) { change(s.Image["debian-13"]) }
	}
	// The errors of an image name the image, and no error repeats the
	// address: it can have a password in it.
	tests := []struct {
		name   string
		change func(*VMStoreSpec)
		errs   []string
	}{
		{name: "as it is", change: func(*VMStoreSpec) {}},
		{name: "every namespace", change: func(s *VMStoreSpec) { s.Namespaces = nil }},
		{name: "format raw", change: image(func(i *VMStoreImage) { i.Format = "raw" })},
		{name: "format qcow2", change: image(func(i *VMStoreImage) { i.Format = "qcow2" })},
		{name: "address with a port and a query", change: image(func(i *VMStoreImage) { i.URL = "https://images.example.com:8443/d.qcow2?v=1" })},

		{name: "no use", change: func(s *VMStoreSpec) { s.Use = "" }, errs: []string{"use"}},
		{name: "use backups", change: func(s *VMStoreSpec) { s.Use = "backups" }, errs: []string{"use is not supported", `"images"`}},
		{name: "no type", change: func(s *VMStoreSpec) { s.Type = "" }, errs: []string{"type"}},
		{name: "type s3", change: func(s *VMStoreSpec) { s.Type = "s3" }, errs: []string{"type is not supported", `"https"`}},
		{name: "no image", change: func(s *VMStoreSpec) { s.Image = nil }, errs: []string{"no image"}},
		{name: "image without content", change: func(s *VMStoreSpec) { s.Image["empty"] = nil }, errs: []string{`image "empty"`}},
		{name: "image name with a space", change: func(s *VMStoreSpec) { s.Image["s3cret 13"] = s.Image["debian-13"] }, errs: []string{"name of an image"}},
		{name: "image name is an address", change: func(s *VMStoreSpec) { s.Image["https://h/?t=s3cret"] = nil }, errs: []string{"name of an image"}},
		{name: "image without a name", change: func(s *VMStoreSpec) { s.Image[""] = s.Image["debian-13"] }, errs: []string{"name of an image"}},
		{name: "empty list of namespaces", change: func(s *VMStoreSpec) { s.Namespaces = []string{} }, errs: []string{"namespaces is empty", "leave it out"}},
		{name: "namespace with a glob", change: func(s *VMStoreSpec) { s.Namespaces = []string{"prod", "*"} }, errs: []string{"name in namespaces"}},
		{name: "empty namespace", change: func(s *VMStoreSpec) { s.Namespaces = []string{""} }, errs: []string{"name in namespaces"}},

		{name: "no address", change: image(func(i *VMStoreImage) { i.URL = "" }), errs: []string{`image "debian-13"`, "url"}},
		{name: "http", change: image(func(i *VMStoreImage) { i.URL = "http://s3cret.example.com/d.qcow2" }), errs: []string{`image "debian-13"`, "https"}},
		{name: "file", change: image(func(i *VMStoreImage) { i.URL = "file:///s3cret" }), errs: []string{`image "debian-13"`, "https"}},
		{name: "path", change: image(func(i *VMStoreImage) { i.URL = "/s3cret/d.qcow2" }), errs: []string{`image "debian-13"`, "https"}},
		{name: "no host", change: image(func(i *VMStoreImage) { i.URL = "https:///s3cret" }), errs: []string{`image "debian-13"`, "host"}},
		{name: "port without a host", change: image(func(i *VMStoreImage) { i.URL = "https://:443/s3cret" }), errs: []string{`image "debian-13"`, "host"}},
		{name: "user", change: image(func(i *VMStoreImage) { i.URL = "https://s3cret@example.com/d.qcow2" }), errs: []string{`image "debian-13"`, "user name"}},
		{name: "user and password", change: image(func(i *VMStoreImage) { i.URL = "https://bob:s3cret@example.com/d.qcow2" }), errs: []string{`image "debian-13"`, "user name"}},
		{name: "address with a fragment", change: image(func(i *VMStoreImage) { i.URL += "#s3cret" }), errs: []string{`image "debian-13"`, `"#"`}},
		{name: "address with an empty fragment", change: image(func(i *VMStoreImage) { i.URL += "#" }), errs: []string{`image "debian-13"`, `"#"`}},
		{name: "address that does not parse", change: image(func(i *VMStoreImage) { i.URL = "https://bob:s3cret@example.com:x/d.qcow2" }), errs: []string{`image "debian-13"`, "url"}},

		{name: "no checksum", change: image(func(i *VMStoreImage) { i.Checksum = "" }), errs: []string{`image "debian-13"`, "sha256:"}},
		{name: "checksum without its kind", change: image(func(i *VMStoreImage) { i.Checksum = strings.Repeat("0a", 32) }), errs: []string{`image "debian-13"`, "sha256:"}},
		{name: "checksum of 63 digits", change: image(func(i *VMStoreImage) { i.Checksum = i.Checksum[:len(i.Checksum)-1] }), errs: []string{`image "debian-13"`, "sha256:"}},
		{name: "checksum of 65 digits", change: image(func(i *VMStoreImage) { i.Checksum += "0" }), errs: []string{`image "debian-13"`, "sha256:"}},
		{name: "checksum in capitals", change: image(func(i *VMStoreImage) { i.Checksum = "sha256:" + strings.Repeat("0A", 32) }), errs: []string{`image "debian-13"`, "sha256:"}},
		{name: "checksum of another kind", change: image(func(i *VMStoreImage) { i.Checksum = "sha512:" + strings.Repeat("0a", 64) }), errs: []string{`image "debian-13"`, "sha256:"}},
		{name: "format vmdk", change: image(func(i *VMStoreImage) { i.Format = "vmdk" }), errs: []string{`image "debian-13"`, "format is not supported", `"qcow2" or "raw"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := testVMStoreSpec()
			tt.change(spec)
			err := spec.Validate()
			if tt.errs == nil {
				must.NoError(t, err)
				return
			}
			must.Error(t, err)
			for _, want := range tt.errs {
				must.StrContains(t, err.Error(), want)
			}
			must.StrNotContains(t, err.Error(), "s3cret")
		})
	}
}

// The error of the decoder names what it found; ours names only the keys that a
// source has.
func TestDecodeVMStoreSpec(t *testing.T) {
	ci.Parallel(t)

	encoded, err := EncodeObjectPart(testVMStoreSpec())
	must.NoError(t, err)
	spec, err := DecodeVMStoreSpec(encoded)
	must.NoError(t, err)
	must.Eq(t, testVMStoreSpec(), spec)

	const wrongType, unknown = `the value of %q has the wrong type`, "a key is unknown"
	for _, tt := range []struct {
		name string
		part map[string]any
		want string
	}{
		{"use", map[string]any{"use": 1}, fmt.Sprintf(wrongType, "use")},
		{"key in capitals", map[string]any{"USE": 1}, fmt.Sprintf(wrongType, "use")},
		{"default", map[string]any{"default": "s3cret"}, fmt.Sprintf(wrongType, "default")},
		{"namespaces", map[string]any{"namespaces": map[string]any{"s3cret": "s3cret"}}, fmt.Sprintf(wrongType, "namespaces")},
		{"image", map[string]any{"image": map[string]any{"s3cret": "s3cret"}}, fmt.Sprintf(wrongType, "image")},
		{"key of an image", map[string]any{"Image": map[string]any{"s3cret": map[string]any{"url": []any{"s3cret"}}}}, fmt.Sprintf(wrongType, "image")},
		{"unknown key", map[string]any{"s3cret": "s3cret"}, unknown},
		{"unknown key of an image", map[string]any{"image": map[string]any{"s3cret": map[string]any{"s3cret": 1}}}, unknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecodeVMStoreSpec(tt.part)
			must.ErrorContains(t, err, tt.want)
			must.StrNotContains(t, err.Error(), "s3cret")
		})
	}
}

func TestVMStoreSpec_AllowsNamespace(t *testing.T) {
	ci.Parallel(t)

	spec := testVMStoreSpec()
	must.True(t, spec.AllowsNamespace("prod"))
	must.True(t, spec.AllowsNamespace("ci"))
	for _, ns := range []string{"default", "pro", "prod2", "Prod", "", "*"} {
		must.False(t, spec.AllowsNamespace(ns), must.Sprintf("namespace %q", ns))
	}
	spec.Namespaces = nil
	must.True(t, spec.AllowsNamespace("default"))
	spec.Namespaces = []string{}
	must.False(t, spec.AllowsNamespace("default"))
}

// An empty list of namespaces must not get lost on the way into an object: a
// source without the key is open for all.
func TestVMStoreSpec_EncodeKeepsTheEmptyList(t *testing.T) {
	ci.Parallel(t)

	spec := testVMStoreSpec()
	spec.Namespaces = []string{}
	encoded, err := EncodeObjectPart(spec)
	must.NoError(t, err)
	must.Eq(t, any([]any{}), encoded["namespaces"])

	spec.Namespaces = nil
	encoded, err = EncodeObjectPart(spec)
	must.NoError(t, err)
	must.MapNotContainsKey(t, encoded, "namespaces")
}

func TestParseVMImageName(t *testing.T) {
	ci.Parallel(t)

	for _, tt := range []struct{ name, store, image string }{
		{"company/debian-13", "company", "debian-13"},
		{"debian-13", "", "debian-13"},
		{"company/Debian_13.2", "company", "Debian_13.2"},
	} {
		store, image, err := ParseVMImageName(tt.name)
		must.NoError(t, err, must.Sprint(tt.name))
		must.Eq(t, tt.store, store)
		must.Eq(t, tt.image, image)
	}

	for _, name := range []string{
		"", "/", "a/b/c", "/etc/passwd", "company/", "/debian-13", "company//debian-13", "..", "../debian-13", "company/..",
		"${meta.image}", "company/${meta.image}", "debian 13", " debian-13", "debian-13\n", `c:\images\debian`,
		"https://x/y", "https://bob:s3cret@example.com/y", "bob:s3cret@example.com/y", strings.Repeat("a", 129),
	} {
		store, image, err := ParseVMImageName(name)
		must.Error(t, err, must.Sprintf("name %q", name))
		must.StrNotContains(t, err.Error(), "s3cret")
		must.Eq(t, "", store+image)
	}
}
