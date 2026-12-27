// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package paginator

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"
)

// Tokenizer is the interface that must be implemented to provide pagination
// tokens to the Paginator.
type Tokenizer interface {
	// GetToken returns the pagination token for the given element.
	GetToken(interface{}) string
}

// TokenComparer is implemented by a Tokenizer whose tokens do not sort as
// strings in the order of their elements.
type TokenComparer interface {
	// CompareTokens returns -1, 0 or +1 as token a orders before, with or
	// after token b.
	CompareTokens(a, b string) int
}

// IDGetter is the interface that must be implemented by structs that need to
// have their ID as part of the pagination token.
type IDGetter interface {
	GetID() string
}

// NamespaceGetter is the interface that must be implemented by structs that
// need to have their Namespace as part of the pagination token.
type NamespaceGetter interface {
	GetNamespace() string
}

// CreateIndexGetter is the interface that must be implemented by structs that
// need to have their CreateIndex as part of the pagination token.
type CreateIndexGetter interface {
	GetCreateIndex() uint64
}

// StructsTokenizerOptions is the configuration provided to a StructsTokenizer.
//
// These are some of the common use cases:
//
// Structs that can be uniquely identified with only its own ID:
//
//	StructsTokenizerOptions {
//	    WithID: true,
//	}
//
// Structs that are only unique within their namespace:
//
//	StructsTokenizerOptions {
//	    WithID:        true,
//	    WithNamespace: true,
//	}
//
// Structs that can be sorted by their create index should also set
// `WithCreateIndex` to `true` along with the other options:
//
//	StructsTokenizerOptions {
//	    WithID:          true,
//	    WithNamespace:   true,
//	    WithCreateIndex: true,
//	}
type StructsTokenizerOptions struct {
	WithCreateIndex bool
	WithNamespace   bool
	WithID          bool
}

// StructsTokenizer is an pagination token generator that can create different
// formats of pagination tokens based on common fields found in the structs
// package.
type StructsTokenizer struct {
	opts StructsTokenizerOptions
}

// NewStructsTokenizer returns a new StructsTokenizer.
func NewStructsTokenizer(_ Iterator, opts StructsTokenizerOptions) StructsTokenizer {
	return StructsTokenizer{
		opts: opts,
	}
}

func (it StructsTokenizer) GetToken(raw interface{}) string {
	if raw == nil {
		return ""
	}

	parts := []string{}

	if it.opts.WithCreateIndex {
		token := raw.(CreateIndexGetter).GetCreateIndex()
		parts = append(parts, fmt.Sprintf("%v", token))
	}

	if it.opts.WithNamespace {
		token := raw.(NamespaceGetter).GetNamespace()
		parts = append(parts, token)
	}

	if it.opts.WithID {
		token := raw.(IDGetter).GetID()
		parts = append(parts, token)
	}

	// Use a character that is not part of validNamespaceName as separator to
	// avoid accidentally generating collisions.
	// For example, namespace `a` and job `b-c` would collide with namespace
	// `a-b` and job `c` into the same token `a-b-c`, since `-` is an allowed
	// character in namespace.
	return strings.Join(parts, ".")
}

// CompareTokens orders tokens part by part, as the tables order their elements.
// As strings "10.x" sorts before "9.y", and "dev-eu.x" before "dev.y", since "-"
// sorts before the separator: a page then began with elements of a page before.
func (it StructsTokenizer) CompareTokens(a, b string) int {
	if it.opts.WithCreateIndex {
		aIndex, aRest, _ := strings.Cut(a, ".")
		bIndex, bRest, _ := strings.Cut(b, ".")
		aNum, aErr := strconv.ParseUint(aIndex, 10, 64)
		bNum, bErr := strconv.ParseUint(bIndex, 10, 64)
		if aErr != nil || bErr != nil {
			return strings.Compare(a, b)
		}
		if c := cmp.Compare(aNum, bNum); c != 0 {
			return c
		}
		a, b = aRest, bRest
	}
	if it.opts.WithNamespace {
		// The name of a namespace has no separator, an ID can have one
		aNamespace, aID, _ := strings.Cut(a, ".")
		bNamespace, bID, _ := strings.Cut(b, ".")
		if c := strings.Compare(aNamespace, bNamespace); c != 0 {
			return c
		}
		a, b = aID, bID
	}
	return strings.Compare(a, b)
}
