// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// The kv-entry resources of a release (Norca): keys of the built-in Consul
// KV of Norca, which the servers keep for the Consul-compatible API of the
// clients, in the bucket of the system bus (backend "bus") or in Variables
// (backend "variables"). A release owns a key as it owns a Variable: it
// writes it with check-and-set, records the hash of its value for drift and
// deletes it when it leaves the release. An external NATS and a real Consul
// are not supported.

// The backends of a kv-entry.
const (
	// ReleaseKVBackendAuto is the bucket of the system bus when the servers
	// run a system bus, Variables otherwise, as the backend "auto" of the
	// clients resolves it.
	ReleaseKVBackendAuto = "auto"

	// ReleaseKVBackendBus is the bucket of the system bus.
	ReleaseKVBackendBus = "bus"

	// ReleaseKVBackendVariables keeps a key in the Variable
	// "<path>/<key>" (the key encoded as consulkv.EncodeVariablesKey does).
	ReleaseKVBackendVariables = "variables"
)

const (
	// ReleaseKVDefaultPath is the Variables path of the keys of the kv block
	// of the clients when it names none.
	ReleaseKVDefaultPath = "consul/kv"

	// ReleaseKVMaxBusValue is the largest value of a key on the bus backend,
	// as the ConsulKV endpoint takes it (and Consul).
	ReleaseKVMaxBusValue = 512 * 1024

	// ReleaseKVMaxVariableSize is the largest Variable of a key on the
	// variables backend: the size of its items (names and values, a value
	// that is no UTF-8 in base64), as Variables take it.
	ReleaseKVMaxVariableSize = maxVariableSize

	// ReleaseKVMaxVariablePath is the longest Variables path of a key on the
	// variables backend.
	ReleaseKVMaxVariablePath = 128
)

var (
	// releaseKVKey are the characters of a key of a release.
	releaseKVKey = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

	// releaseKVPath is the form of the Variables path of the keys, as the kv
	// block of the clients takes it.
	releaseKVPath = regexp.MustCompile(`^[a-zA-Z0-9-_~/]{1,64}$`)
)

// ReleaseKVEntry is a key of the built-in Consul KV that a release owns.
// Namespace and Path are the key space: the namespace and the Variables path
// of the kv block of the clients that read the key (the release namespace
// and consul/kv when empty). Backend is auto (empty), bus or variables; the
// servers resolve it and it is not part of the identity of the key.
type ReleaseKVEntry struct {
	Namespace string
	Path      string
	Key       string
	Value     []byte

	// Flags are the flags of the key; the bus backend keeps none.
	Flags uint64

	// CreateOnly keys are created when missing and never written again: an
	// application may change them, and their value is never drift. Leaving
	// the release deletes them like any other key.
	CreateOnly bool

	Backend string
}

// ReleaseKVEntryRef is what the reference of a kv-entry records beyond its
// name: the Variables path, which the name "<path>/<key>" does not tell
// apart from the key, the backend as the release asks for it and whether
// the key is created only.
type ReleaseKVEntryRef struct {
	Path       string `json:"path"`
	Backend    string `json:"backend,omitempty"`
	CreateOnly bool   `json:"createOnly,omitempty"`
}

// ReleaseKVPath returns the Variables path of a key space: path without
// leading and trailing slashes, ReleaseKVDefaultPath when empty.
func ReleaseKVPath(path string) string {
	path = strings.Trim(path, "/")
	if path == "" {
		return ReleaseKVDefaultPath
	}
	return path
}

// KVPath returns the Variables path of the key space of the key.
func (e *ReleaseKVEntry) KVPath() string {
	return ReleaseKVPath(e.Path)
}

// BackendName returns the backend the key asks for: auto when empty.
func (e *ReleaseKVEntry) BackendName() string {
	if e.Backend == "" {
		return ReleaseKVBackendAuto
	}
	return e.Backend
}

// RefName returns the name of the reference of the key: "<path>/<key>".
func (e *ReleaseKVEntry) RefName() string {
	return e.KVPath() + "/" + e.Key
}

// Copy returns a deep copy of the entry.
func (e *ReleaseKVEntry) Copy() *ReleaseKVEntry {
	if e == nil {
		return nil
	}
	ne := *e
	ne.Value = slices.Clone(e.Value)
	return &ne
}

// Copy returns a copy of the reference part.
func (r *ReleaseKVEntryRef) Copy() *ReleaseKVEntryRef {
	if r == nil {
		return nil
	}
	nr := *r
	return &nr
}

// KVEntryKey returns the key of a kv-entry reference: its name without the
// Variables path.
func (r *ReleaseResourceRef) KVEntryKey() string {
	if r.KVEntry == nil {
		return r.Name
	}
	return strings.TrimPrefix(r.Name, r.KVEntry.Path+"/")
}

// Validate checks what does not depend on the backend: the key (letters,
// digits, ".", "_", "/" and "-", no leading slash, no ".." segment), the
// Variables path, the backend (bus, variables or auto; an external NATS
// and a disabled KV are refused) and the size of the value against the
// largest a backend takes. The limits of the resolved backend are checked by
// the servers. An error never holds the value.
func (e *ReleaseKVEntry) Validate() error {
	switch {
	case e.Key == "":
		return fmt.Errorf("a kv-entry needs a key")
	case !releaseKVKey.MatchString(e.Key):
		return fmt.Errorf("the key %q of a kv-entry may hold letters, digits, \".\", \"_\", \"/\" and \"-\" only", e.Key)
	case strings.HasPrefix(e.Key, "/"):
		return fmt.Errorf("the key %q of a kv-entry starts with a slash", e.Key)
	case slices.Contains(strings.Split(e.Key, "/"), ".."):
		return fmt.Errorf("the key %q of a kv-entry has a \"..\" segment", e.Key)
	}
	if !releaseKVPath.MatchString(e.KVPath()) {
		return fmt.Errorf("the path %q of the kv-entry %q must be a Variables path of at most 64 characters (letters, digits, -, _, ~ and /)",
			e.Path, e.Key)
	}
	switch e.Backend {
	case "", ReleaseKVBackendAuto, ReleaseKVBackendBus, ReleaseKVBackendVariables:
	case "nats":
		return fmt.Errorf("the kv-entry %q names the backend nats: a release manages the built-in Consul KV of Norca only (bus, variables or auto), not an external NATS", e.Key)
	case "disabled":
		return fmt.Errorf("the kv-entry %q names the backend disabled: a key is kept by the backend bus or variables (or auto)", e.Key)
	default:
		return fmt.Errorf("the kv-entry %q names the unknown backend %q: bus, variables or auto", e.Key, e.Backend)
	}
	if len(e.Value) > ReleaseKVMaxBusValue {
		return fmt.Errorf("the value of the kv-entry %q has %d bytes, at most %d are allowed", e.Key, len(e.Value), ReleaseKVMaxBusValue)
	}
	if e.Backend == ReleaseKVBackendBus && e.Flags != 0 {
		return fmt.Errorf("the kv-entry %q has flags, which the bus backend of the Consul KV does not keep", e.Key)
	}
	return nil
}
