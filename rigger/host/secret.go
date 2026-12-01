// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
)

// redacted is what a Sensitive value shows instead of itself.
const redacted = "(sensitive)"

// ErrSensitive is returned when a Sensitive value is encoded as JSON or
// text.
var ErrSensitive = errors.New("host: a sensitive value is not encoded")

// Sensitive is a value that must not appear in a plan, a log or a revision
// (design 6.3). Printed with the fmt package, with any verb, or logged with
// slog it shows "(sensitive)"; encoded as JSON or text it fails with
// ErrSensitive. Only Reveal gives the value, where it is handed to the
// secret store.
//
// The zero value is an empty sensitive value. Two values are compared by
// what Reveal gives, not with ==.
type Sensitive struct {
	// value is behind a pointer. Where fmt can't call the methods of a type
	// (a field that is not exported, a verb it refuses for a whole argument)
	// it prints the fields by reflection: of a string its text, of a pointer
	// in a struct its address.
	value *string
}

// NewSensitive wraps a value that must not be shown.
func NewSensitive(value string) Sensitive {
	return Sensitive{value: &value}
}

// Reveal returns the value. Call it only where the value goes to the secret
// store or to the workload, never for output.
func (s Sensitive) Reveal() string {
	if s.value == nil {
		return ""
	}

	return *s.value
}

// Format implements fmt.Formatter: no verb and no flag shows the value.
// Without it fmt calls String only for the verbs of a string, and prints
// the fields for every other (%d, %t, %c).
func (Sensitive) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, redacted)
}

// String implements fmt.Stringer: it never shows the value.
func (Sensitive) String() string {
	return redacted
}

// GoString implements fmt.GoStringer, for %#v: it never shows the value.
func (Sensitive) GoString() string {
	return redacted
}

// LogValue implements slog.LogValuer: it never shows the value.
func (Sensitive) LogValue() slog.Value {
	return slog.StringValue(redacted)
}

// MarshalJSON refuses to encode the value.
func (Sensitive) MarshalJSON() ([]byte, error) {
	return nil, ErrSensitive
}

// MarshalText refuses to encode the value.
func (Sensitive) MarshalText() ([]byte, error) {
	return nil, ErrSensitive
}

// Secret is a secret a stack creates once (design 6.3, 12.6): the
// generated passwords and keys of a stack, and the secrets of its secret
// blocks.
type Secret struct {
	// Namespace is the namespace of the secret: of the stack, or of a part
	// of it that names its own. Empty is the namespace the host was made
	// for.
	Namespace string
	// Path is the path of the secret in the secret store.
	Path string
	// Items are the items of the secret.
	Items map[string]Sensitive
	// Overwrite replaces the items when the secret exists. Without it an
	// existing secret is left as it is.
	Overwrite bool
	// Replaces, with Overwrite, are the items the caller read: the write
	// replaces only those, as a check and set. A secret that has others by
	// then stays, and Ensure reports that it wrote nothing.
	Replaces map[string]Sensitive
	// Owner is the stack the secret is of (StackOwner): Ensure records it
	// with a secret it creates without Overwrite, and an overwrite keeps
	// the owner the secret has. Read returns it; empty for a secret of no
	// stack, as one made by hand. The engine does not write or keep a secret
	// another stack owns.
	Owner string
}

// ReplacesOnly reports whether a write of the secret may replace the items
// the store has now (Replaces).
func (s Secret) ReplacesOnly(now map[string]Sensitive) bool {
	return maps.EqualFunc(s.Replaces, now, func(a, b Sensitive) bool { return a.Reveal() == b.Reveal() })
}

// Secrets is the secret store of the cluster, in its namespaces.
type Secrets interface {
	// Ensure creates the secret unless it exists, or replaces its items
	// with Overwrite. It reports whether it wrote.
	Ensure(ctx context.Context, secret Secret) (written bool, err error)
	// Read returns the secret of a path in a namespace (empty: the
	// namespace the host was made for), its items and its Owner, or an
	// error matching ErrNotFound. The engine reads the generated values of
	// a stack and its secrets to plan them.
	Read(ctx context.Context, namespace, path string) (Secret, error)
}
