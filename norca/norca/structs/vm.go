// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// The built-in VM driver (design/vm-runtime.md): the sources of its images,
// and what a node asks the servers for before it starts a VM.
const (
	// VMGroup is the group of the objects of virtual machines.
	VMGroup = "vm.norca.io"

	// VMStoreKind is the kind of a source of images: a cluster scoped object
	// that only administrators write. A job names the source and the image,
	// never an address.
	VMStoreKind = "VMStore"

	// VMStoreUseImages is the use of a source of images.
	VMStoreUseImages = "images"

	// VMStoreTypeHTTPS is the type of a source with fixed files of a web
	// server.
	VMStoreTypeHTTPS = "https"

	// VMImageFormatQCOW2 and VMImageFormatRaw are the formats of an image.
	// An image without a format is a qcow2 image.
	VMImageFormatQCOW2 = "qcow2"
	VMImageFormatRaw   = "raw"
)

var (
	// validVMImageName is the name of an image in its source. It has the
	// form of the name of an object, so a name of a source and an image has
	// one slash, and no part of it is a path, an address or a variable.
	validVMImageName = validCustomObjectName

	// validVMImageDigest is the checksum of an image.
	validVMImageDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// VMStoreSpec is the spec of a VMStore object.
type VMStoreSpec struct {
	Use  string `json:"use"`
	Type string `json:"type"`

	// Namespaces are the namespaces that can use the source. Every namespace
	// can if it is nil. An empty list is not the same, and Validate refuses
	// it: who takes the last namespace away does not mean to open the source
	// to all. So it must not get lost when the spec is encoded (omitzero).
	Namespaces []string `json:"namespaces,omitzero"`

	// Default marks the source of the images that are named without one.
	// At most one source is the default.
	Default bool `json:"default,omitempty"`

	// Image has the images of the source by name.
	Image map[string]*VMStoreImage `json:"image"`
}

// VMStoreImage is an image of a source.
type VMStoreImage struct {
	URL string `json:"url"`

	// Checksum is "sha256:" and the digest of the file behind URL.
	Checksum string `json:"checksum"`

	// Format is the format of the file, VMImageFormatQCOW2 if it is empty.
	Format string `json:"format,omitempty"`
}

// DecodeVMStoreSpec decodes the spec of a source that somebody writes, and
// refuses keys that a source does not have.
//
// An address with a password can be in any place of it by mistake, also as a
// key, and more people read an error than a source: a release keeps it in its
// status. So the error of the decoder, which names what it found, is not
// passed on, and ours names only the keys that a source has.
func DecodeVMStoreSpec(part map[string]any) (*VMStoreSpec, error) {
	buf, err := json.Marshal(part)
	if err != nil {
		return nil, errors.New("the spec has no JSON form")
	}
	dec := json.NewDecoder(bytes.NewReader(buf))
	dec.DisallowUnknownFields()
	spec := &VMStoreSpec{}
	err = dec.Decode(spec)
	if err == nil {
		return spec, nil
	}
	if wrongType, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		// The decoder takes a key in capitals too, and names it as it is.
		found, _, _ := strings.Cut(wrongType.Field, ".")
		for _, key := range []string{"use", "type", "namespaces", "default", "image"} {
			if strings.EqualFold(found, key) {
				return nil, fmt.Errorf("the value of %q has the wrong type", key)
			}
		}
		return nil, errors.New("a value has the wrong type")
	}
	return nil, errors.New("a key is unknown: a source has use, type, namespaces, default and image, " +
		"and an image has url, checksum and format")
}

// Validate checks the spec. Its errors name a key, and an image by its name if
// that is a right one, but repeat no other text of the spec: see
// DecodeVMStoreSpec.
func (s *VMStoreSpec) Validate() error {
	if s.Use != VMStoreUseImages {
		return fmt.Errorf("use is not supported, it must be %q", VMStoreUseImages)
	}
	if s.Type != VMStoreTypeHTTPS {
		return fmt.Errorf("type is not supported, it must be %q", VMStoreTypeHTTPS)
	}
	if s.Namespaces != nil && len(s.Namespaces) == 0 {
		return errors.New("namespaces is empty: name a namespace, or leave it out to open the source to every namespace")
	}
	for _, ns := range s.Namespaces {
		// A pattern would look like a rule and allow nothing.
		if !validNamespaceName.MatchString(ns) {
			return fmt.Errorf("a name in namespaces is invalid, it must match regex %s", validNamespaceName)
		}
	}
	if len(s.Image) == 0 {
		return errors.New("the source has no image")
	}
	for name := range s.Image {
		if !validVMImageName.MatchString(name) {
			return fmt.Errorf("the name of an image is invalid, it must match regex %s", validVMImageName)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.Image)) {
		if err := s.Image[name].validate(); err != nil {
			return fmt.Errorf("image %q: %w", name, err)
		}
	}
	return nil
}

func (i *VMStoreImage) validate() error {
	if i == nil {
		return errors.New("url and checksum are required")
	}
	if i.URL == "" {
		return errors.New("url is required")
	}
	// The error of the parser has parts of the address in it.
	u, err := url.Parse(i.URL)
	switch {
	case err != nil:
		return errors.New("url is not a valid address")
	case u.Scheme != "https":
		return errors.New("url must be an address with https")
	case u.User != nil:
		return errors.New("url must have no user name and no password: everybody who can read the source sees them")
	case u.Hostname() == "":
		return errors.New("url has no host")
	case strings.Contains(i.URL, "#"):
		return errors.New(`url must have no "#": what comes after it is never sent to the server`)
	}
	if !validVMImageDigest.MatchString(i.Checksum) {
		return errors.New(`checksum must be "sha256:" and 64 hexadecimal digits in lower case`)
	}
	switch i.Format {
	case "", VMImageFormatQCOW2, VMImageFormatRaw:
		return nil
	}
	return fmt.Errorf("format is not supported, it must be %q or %q", VMImageFormatQCOW2, VMImageFormatRaw)
}

// AllowsNamespace reports whether jobs of the namespace can use the source.
func (s *VMStoreSpec) AllowsNamespace(ns string) bool {
	return s.Namespaces == nil || slices.Contains(s.Namespaces, ns)
}

// ParseVMImageName splits the name of an image in a job, "<source>/<image>"
// or "<image>". The store is empty for an image of the default source. The
// error does not repeat the name, because it can be an address with a
// password.
func ParseVMImageName(name string) (store, image string, err error) {
	store, image, named := strings.Cut(name, "/")
	if !named {
		store, image = "", name
	}
	if named && !validCustomObjectName.MatchString(store) || !validVMImageName.MatchString(image) {
		return "", "", errors.New(`invalid name of an image: it must be "<source>/<image>", or "<image>" for the default source, ` +
			"and not an address, a path or a variable")
	}
	return store, image, nil
}

// VMImageSourceRequest asks for the source of the image of a task. A node
// asks for its own allocations only.
type VMImageSourceRequest struct {
	AllocID string
	Task    string
	QueryOptions
}

// VMImageSourceResponse is the reply to a VMImageSourceRequest.
type VMImageSourceResponse struct {
	Image *VMImageSource
	QueryMeta
}

// VMImageSource is where a node loads an image from.
type VMImageSource struct {
	// Name is "<source>/<image>".
	Name string

	// Digest is "sha256:" and the digest that the file behind URL must have.
	Digest string
	URL    string
	Format string
}
