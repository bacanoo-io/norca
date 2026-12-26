// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package consulkv

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"
	"unicode/utf8"
)

// exportVersion is the version of the export format.
const exportVersion = 1

// Export is the content of the key-value bucket of the Consul KV in a
// backup: every key with its value.
type Export struct {
	Version int
	Bucket  string
	Entries []*Entry
}

// Entry is a key of the Consul KV: the namespace and the Variables path of
// the key (see ScopePrefix), the Consul key (not the NATS key), its value
// and the revision it had in the bucket.
type Entry struct {
	Namespace string
	Path      string
	Key       string
	Value     []byte
	Revision  uint64
	Created   time.Time

	// BusKey is set only in the JSON of an export: see BusKey. Decode reads
	// the namespace, the path and the key from it.
	BusKey string `json:",omitempty"`
}

// BusKey returns the key as the bucket has it ("<namespace>.<path>.<key>") when
// its namespace, its path or the key itself is not UTF-8, else "". A Consul key
// may hold any bytes, and JSON has no form for them: they are lost without an
// error, and the value, which is sealed for its key, does not open any more. So
// whatever carries a key of a backup in JSON carries this one beside it.
func BusKey(namespace, path, key string) string {
	if utf8.ValidString(namespace) && utf8.ValidString(path) && utf8.ValidString(key) {
		return ""
	}
	return ScopePrefix(namespace, path) + EncodeKey(key)
}

// Encode returns the JSON of an export.
func Encode(e *Export) ([]byte, error) {
	out := Export{Version: exportVersion, Bucket: e.Bucket, Entries: slices.Clone(e.Entries)}
	for i, en := range out.Entries {
		if k := BusKey(en.Namespace, en.Path, en.Key); k != "" {
			withKey := *en
			withKey.BusKey = k
			out.Entries[i] = &withKey
		}
	}
	return json.Marshal(&out)
}

// Decode reads an export.
func Decode(r io.Reader) (*Export, error) {
	var e Export
	if err := json.NewDecoder(r).Decode(&e); err != nil {
		return nil, fmt.Errorf("invalid Consul KV export: %w", err)
	}
	if e.Version != exportVersion {
		return nil, fmt.Errorf("unsupported Consul KV export version %d", e.Version)
	}
	for _, en := range e.Entries {
		if en == nil {
			return nil, errors.New("invalid Consul KV export: an entry is null")
		}
		if en.BusKey == "" {
			continue
		}
		var err error
		if en.Namespace, en.Path, en.Key, err = SplitScopedKey(en.BusKey); err != nil {
			return nil, fmt.Errorf("invalid Consul KV export: %w", err)
		}
		en.BusKey = ""
	}
	return &e, nil
}

// Entry returns the entry of a key under path in namespace, nil if the
// export has none.
func (e *Export) Entry(namespace, path, key string) *Entry {
	if e == nil {
		return nil
	}
	for _, en := range e.Entries {
		if en.Namespace == namespace && en.Path == path && en.Key == key {
			return en
		}
	}
	return nil
}
