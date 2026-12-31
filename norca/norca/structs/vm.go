// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/dustin/go-humanize"
	"github.com/hashicorp/go-multierror"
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

	// VMDriver is the name of the task driver that runs a VM.
	VMDriver = "vm"

	// VMHypervisorQEMU is the only hypervisor.
	VMHypervisorQEMU = "qemu"

	// VMFirmwareUEFI and VMFirmwareBIOS are what starts the guest. A VM
	// starts with UEFI if the job does not say it.
	VMFirmwareUEFI = "uefi"
	VMFirmwareBIOS = "bios"

	// VMImageBlockedCode is the code of the answer of VM.ImageSource if an
	// administrator has blocked the image. No other refusal has it. A node then
	// does not start the VM, also if it has the image.
	VMImageBlockedCode = http.StatusLocked

	// MaxVMVCPUs is the most processors that a VM can have. The definition of a VM
	// has an element for each one, so without a limit a job could take all memory of
	// a client. QEMU can have a lower limit of its own.
	MaxVMVCPUs = 1024

	// maxVMBlockedImages is the most digests that one source can block.
	maxVMBlockedImages = 1000
)

var (
	// validVMImageName is the name of an image in its source. It has the
	// form of the name of an object, so a name of a source and an image has
	// one slash, and no part of it is a path, an address or a variable.
	validVMImageName = validCustomObjectName

	// validVMImageDigest is the checksum of an image.
	validVMImageDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

	// validVMMachine is a machine type of QEMU with its version, as
	// "pc-q35-7.2" or "pc-q35-rhel9.4.0". A name without a version, as "q35",
	// is other hardware on each host. The name becomes a part of a constraint.
	validVMMachine = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*-[a-z]*[0-9]+(\.[0-9]+)+[a-z0-9._-]*$`)

	// plainConfigKey is a key that an error can repeat. Everything else can be
	// a value in the wrong place.
	plainConfigKey = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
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

	// Image has the images of the source by name. A source with a list of
	// blocked images can have none.
	Image map[string]*VMStoreImage `json:"image,omitzero"`

	// Blocked are the digests of images that no VM may start from: in the whole
	// region, in every namespace and from every source.
	Blocked []string `json:"blocked,omitempty"`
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
		for _, key := range []string{"use", "type", "namespaces", "default", "image", "blocked"} {
			if strings.EqualFold(found, key) {
				return nil, fmt.Errorf("the value of %q has the wrong type", key)
			}
		}
		return nil, errors.New("a value has the wrong type")
	}
	return nil, errors.New("a key is unknown: a source has use, type, namespaces, default, image and blocked, " +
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
	if len(s.Image) == 0 && len(s.Blocked) == 0 {
		return errors.New("the source has neither image nor blocked: it needs one of them")
	}
	if err := s.validateBlocked(); err != nil {
		return err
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

func (s *VMStoreSpec) validateBlocked() error {
	if n := len(s.Blocked); n > maxVMBlockedImages {
		return fmt.Errorf("blocked has %d digests, it can have at most %d", n, maxVMBlockedImages)
	}
	seen := make(map[string]int, len(s.Blocked))
	for i, digest := range s.Blocked {
		if !validVMImageDigest.MatchString(digest) {
			return fmt.Errorf(`blocked: entry %d must be "sha256:" and 64 hexadecimal digits in lower case`, i+1)
		}
		if first, twice := seen[digest]; twice {
			return fmt.Errorf("blocked: entry %d is the same as entry %d", i+1, first)
		}
		seen[digest] = i + 1
	}
	return nil
}

// BlockedVMImages returns the digests that a VMStore blocks. It reads them alone: a
// source whose other parts cannot be read blocks them too.
func BlockedVMImages(store *CustomObject) []string {
	if store == nil {
		return nil
	}
	values, _ := store.Spec["blocked"].([]any)
	digests := make([]string, 0, len(values))
	for _, value := range values {
		if digest, ok := value.(string); ok {
			digests = append(digests, digest)
		}
	}
	return digests
}

// HasVMImage returns whether a VM of the group has an image with one of the digests.
func (tg *TaskGroup) HasVMImage(digests map[string]bool) bool {
	return slices.ContainsFunc(tg.Tasks, func(task *Task) bool {
		digest, _ := task.Config["image_digest"].(string)
		return task.Driver == VMDriver && digests[digest]
	})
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

// VMTaskConfig is what the servers read in the config of a task with the
// driver "vm". The driver has more keys, see vmTaskKeys.
type VMTaskConfig struct {
	// Image is "<source>/<image>" in a stored job, and can be "<image>" in one
	// that somebody submits.
	Image string

	// ImageDigest is the digest that all instances of a version of the job
	// start. The servers fill it in when the job is submitted.
	ImageDigest string

	// RootSize is the size of the root disk in bytes.
	RootSize int64

	// VCPUs is the number of processors of the guest, 0 if the job does not
	// say it.
	VCPUs int

	Firmware   string
	Agent      bool
	Hypervisor string

	// Pool is the pool of the root disk, "" for the default of the node.
	Pool string

	// QEMUMachine is the machine type of QEMU, "" for the newest one of the
	// host.
	QEMUMachine string
}

// vmTaskKeys are the keys that the config of a VM can have, and vmQEMUKeys
// those of its block qemu.
var (
	vmTaskKeys = []string{"image", "image_digest", "root_size", "vcpus", "firmware", "agent", "hypervisor", "pool",
		"user_data", "console_log", "qemu"}
	vmQEMUKeys = []string{"machine"}
)

// ParseVMTaskConfig reads the config of a task with the driver "vm". The error
// is a *multierror.Error with all faults, and the config is there with it too:
// it has what could be read.
//
// Any value can have a password in it, such as an address that was written as
// the image, or the user data itself instead of its file. So an error names the
// key and never repeats the value.
//
// No text can have a variable: the client replaces them later, and the driver
// would get something else than what was checked here.
func ParseVMTaskConfig(config map[string]any) (*VMTaskConfig, error) {
	r := &vmConfigReader{config: config, prefix: "config"}
	c := &VMTaskConfig{Firmware: VMFirmwareUEFI, Hypervisor: VMHypervisorQEMU}

	var ok bool
	if c.Image, ok = r.text("image"); !ok {
		r.required("image", `the name of an image, "<source>/<image>"`)
	} else if _, _, err := ParseVMImageName(c.Image); err != nil {
		r.fail("config.image: %w", err)
	}
	if c.ImageDigest, ok = r.text("image_digest"); ok && !validVMImageDigest.MatchString(c.ImageDigest) {
		r.fail(`config.image_digest must be "sha256:" and 64 hexadecimal digits in lower case: leave it out, and the servers fill it in`)
	}
	if size, ok := r.text("root_size"); !ok {
		r.required("root_size", `the size of the root disk, for example "20GiB"`)
	} else if c.RootSize, ok = vmDiskSize(size); !ok {
		r.fail(`config.root_size must be a size with its unit, for example "20GiB"`)
	}
	if value, ok := r.value("vcpus"); ok {
		if c.VCPUs, ok = wholeNumber(value, MaxVMVCPUs); !ok {
			r.fail("config.vcpus must be a whole number from 1 to %d, and not a variable or a text", MaxVMVCPUs)
		}
	}
	if firmware, ok := r.text("firmware"); ok {
		if c.Firmware = firmware; firmware != VMFirmwareUEFI && firmware != VMFirmwareBIOS {
			r.fail("config.firmware must be %q or %q", VMFirmwareUEFI, VMFirmwareBIOS)
		}
	}
	c.Agent = r.flag("agent")
	if hypervisor, ok := r.text("hypervisor"); ok {
		if c.Hypervisor = hypervisor; hypervisor != VMHypervisorQEMU {
			r.fail("config.hypervisor must be %q: there is no other one yet", VMHypervisorQEMU)
		}
	}
	if c.Pool, ok = r.text("pool"); ok && !validCustomObjectName.MatchString(c.Pool) {
		r.fail("config.pool must be the name of a pool in the config of the clients, and not a path or a variable")
	}
	if file, ok := r.text("user_data"); ok && !isTaskFile(file) {
		r.fail(`config.user_data must be the path of a file of the task below "local/" or "secrets/", without a variable, ` +
			`for example "local/user-data" as the destination of a template, and not the data itself`)
	}
	r.flag("console_log")
	r.unknownKeys(vmTaskKeys)

	if value, ok := r.value("qemu"); ok {
		block, ok := singleBlock(value)
		if !ok {
			r.fail("config.qemu must be one block")
		}
		qemu := &vmConfigReader{config: block, prefix: "config.qemu"}
		if c.QEMUMachine, ok = qemu.text("machine"); ok && (len(c.QEMUMachine) > 64 || !validVMMachine.MatchString(c.QEMUMachine)) {
			qemu.fail(`config.qemu.machine must have a number, for example "pc-q35-7.2": a name without one is other hardware on each host`)
		}
		qemu.unknownKeys(vmQEMUKeys)
		r.errs = multierror.Append(r.errs, qemu.errs.WrappedErrors()...)
	}
	return c, r.errs.ErrorOrNil()
}

// vmConfigReader reads the keys of a block of a config, and collects the
// faults. A key with null is not there, as for the drivers.
type vmConfigReader struct {
	config map[string]any
	prefix string
	errs   *multierror.Error
}

func (r *vmConfigReader) fail(format string, args ...any) {
	r.errs = multierror.Append(r.errs, fmt.Errorf(format, args...))
}

func (r *vmConfigReader) value(key string) (any, bool) {
	value := r.config[key]
	return value, value != nil
}

// required reports a key that is not there. One with a wrong type was reported
// before.
func (r *vmConfigReader) required(key, what string) {
	if _, ok := r.value(key); !ok {
		r.fail("%s.%s is required: %s", r.prefix, key, what)
	}
}

func (r *vmConfigReader) text(key string) (string, bool) {
	value, ok := r.value(key)
	if !ok {
		return "", false
	}
	text, ok := value.(string)
	if !ok {
		r.fail("%s.%s must be a string", r.prefix, key)
	}
	return text, ok
}

func (r *vmConfigReader) flag(key string) bool {
	value, ok := r.value(key)
	if !ok {
		return false
	}
	flag, ok := value.(bool)
	if !ok {
		r.fail("%s.%s must be true or false", r.prefix, key)
	}
	return flag
}

func (r *vmConfigReader) unknownKeys(known []string) {
	for _, key := range slices.Sorted(maps.Keys(r.config)) {
		if slices.Contains(known, key) {
			continue
		}
		name := "a key"
		if plainConfigKey.MatchString(key) {
			name = fmt.Sprintf("the key %q", key)
		}
		r.fail("%s: %s is unknown, there are %s", r.prefix, name, strings.Join(known, ", "))
	}
}

// vmDiskSize reads the size of a disk. A number without a unit would mean bytes,
// which nobody wants for a disk.
func vmDiskSize(text string) (int64, bool) {
	if !strings.ContainsFunc(text, unicode.IsLetter) {
		return 0, false
	}
	size, err := humanize.ParseBytes(text)
	if err != nil || size < humanize.MiByte || size > 1<<62 {
		return 0, false
	}
	return int64(size), true
}

// wholeNumber reads a whole number from 1 to most. The type of a number in a config
// depends on the way to the servers.
func wholeNumber(value any, most int) (int, bool) {
	var n float64
	switch v := value.(type) {
	case int:
		n = float64(v)
	case int64:
		n = float64(v)
	case uint64:
		n = float64(v)
	case float64:
		n = v
	}
	if n < 1 || n > float64(most) || n != math.Trunc(n) {
		return 0, false
	}
	return int(n), true
}

// isTaskFile reports whether the path is one of a file of the task that comes
// into the guest. The client replaces variables and directives in a config
// before the driver gets it, and what they stand for can lead out of the
// directory of the task. Somebody who may only dispatch a job can choose it.
func isTaskFile(file string) bool {
	return (strings.HasPrefix(file, "local/") || strings.HasPrefix(file, "secrets/")) &&
		path.Clean(file) == file && !strings.ContainsAny(file, "\r\n") &&
		!strings.Contains(file, "${") && !strings.Contains(file, "%{")
}

// singleBlock returns the block of a config that can be there once: a list with
// one map from a job file, and also the map alone in JSON.
func singleBlock(value any) (map[string]any, bool) {
	switch v := value.(type) {
	case map[string]any:
		return v, true
	case []map[string]any:
		if len(v) == 1 {
			return v[0], true
		}
	case []any:
		if len(v) == 1 {
			block, ok := v[0].(map[string]any)
			return block, ok
		}
	}
	return nil, false
}

// VMImageNoSourceCode is the code of the answer that the namespace can use no source
// with the name of the image, because it has no right or there is none. Nothing else
// answers with it: a forbidden can also refuse the node.
const VMImageNoSourceCode = http.StatusGone

// VMImageSourceRequest asks for the source of the image of a task. A node
// asks for its own allocations only.
type VMImageSourceRequest struct {
	AllocID string
	Task    string

	// MinIndex is the ModifyIndex of the allocation that the node has. A state before
	// it can lack the allocation.
	MinIndex uint64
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

// ValidVMPoolName reports whether a job can name a pool like this.
func ValidVMPoolName(name string) bool { return validCustomObjectName.MatchString(name) }
