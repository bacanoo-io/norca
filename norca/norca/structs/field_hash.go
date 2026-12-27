// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"hash"
	"io"
	"sort"
	"strconv"

	"golang.org/x/crypto/blake2b"
)

// fieldHash writes the fields of an object to a hash whose value stands for
// the object. Each text is written with its length and each list with its
// count: without them a text that moves from the end of one field to the start
// of the next, or two entries that become one, would give the same hash.
type fieldHash struct {
	hash.Hash
}

func newFieldHash() fieldHash {
	h, err := blake2b.New256(nil)
	if err != nil {
		panic(err) // only for a key that is too long
	}
	return fieldHash{h}
}

func (h fieldHash) text(s string) {
	_, _ = io.WriteString(h, strconv.Itoa(len(s))+":"+s)
}

func (h fieldHash) number(n int) {
	h.text(strconv.Itoa(n))
}

func (h fieldHash) flag(b bool) {
	h.text(strconv.FormatBool(b))
}

func (h fieldHash) list(items []string) {
	h.number(len(items))
	for _, s := range items {
		h.text(s)
	}
}

// mapping writes m in the order of its keys.
func (h fieldHash) mapping(m map[string]string) {
	h.number(len(m))
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		h.text(k)
		h.text(m[k])
	}
}

// config writes a configuration that is passed on as it is. The format has the
// types of the values and the keys in their order.
func (h fieldHash) config(c map[string]any) {
	if len(c) == 0 {
		h.text("")
		return
	}
	h.text(fmt.Sprintf("%#v", c))
}
