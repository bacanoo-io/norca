// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package objectschema

import (
	"fmt"
	neturl "net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	// maxDefaultDepth bounds the recursion of default filling, which
	// follows references and could otherwise loop.
	maxDefaultDepth = 1000

	// maxDefaultBytes bounds what one ApplyDefaults call fills in, counted
	// as the JSON encoding of the inserted values and their property
	// names (a lower bound of it). It is the size limit of a custom object
	// (structs.MaxCustomObjectSize): a document that got more than this
	// would be refused for its size anyway. Without the bound, nested
	// defaults that reference each other double the document on every
	// level.
	maxDefaultBytes = 256 * 1024

	// maxDefaultSteps bounds the work of one ApplyDefaults call: the
	// properties and entries that it looks at. References can branch on every
	// level without inserting anything.
	maxDefaultSteps = 1 << 22
)

// ErrDefaultsTooLarge is returned by ApplyDefaults when the default values
// of the schema grow the document beyond the limit. The document is then
// only partly filled in and must not be used.
var ErrDefaultsTooLarge = fmt.Errorf("the default values of the schema add more than %d bytes to the document", maxDefaultBytes)

// filler fills in what a compiled schema has default values for.
type filler struct {
	// same are the fillers of the schemas for the same value: the target of
	// the reference first, then those of allOf.
	same []*filler

	// properties are sorted by name, for deterministic results.
	properties []property
	patterns   []patternFiller
	additional *filler

	prefix []*filler
	items  *filler
}

type property struct {
	name string
	*filler

	// value is the default value of the property, if it has one.
	value    any
	hasValue bool
}

type patternFiller struct {
	*meteredRegexp
	*filler
}

func (f *filler) property(name string) bool {
	_, ok := slices.BinarySearchFunc(f.properties, name, func(p property, name string) int {
		return strings.Compare(p.name, name)
	})
	return ok
}

// fillerOf returns the filler of a compiled schema. The library has resolved
// the references. The default values are taken from the document of the schema,
// where they are in the form of the objects that they are filled into; the
// library also leaves out those beside a reference in older drafts.
func (s *Schema) fillerOf(c *jsonschema.Schema) *filler {
	if c == nil {
		return nil
	}
	if f := s.fillers[c]; f != nil {
		return f
	}
	f := &filler{}
	s.fillers[c] = f

	for _, sub := range append([]*jsonschema.Schema{c.Ref}, c.AllOf...) {
		if sub != nil {
			f.same = append(f.same, s.fillerOf(sub))
		}
	}
	for name, sub := range c.Properties {
		p := property{name: name, filler: s.fillerOf(sub)}
		p.value, p.hasValue = s.defaultOf(sub)
		f.properties = append(f.properties, p)
	}
	slices.SortFunc(f.properties, func(a, b property) int { return strings.Compare(a.name, b.name) })
	for re, sub := range c.PatternProperties {
		f.patterns = append(f.patterns, patternFiller{re.(*meteredRegexp), s.fillerOf(sub)})
	}
	slices.SortFunc(f.patterns, func(a, b patternFiller) int { return strings.Compare(a.String(), b.String()) })
	f.additional = s.fillerOf(asSchema(c.AdditionalProperties))

	// "items" is a list of schemas in older drafts, with "additionalItems"
	// for the rest.
	prefix, items := c.PrefixItems, c.Items2020
	switch t := c.Items.(type) {
	case *jsonschema.Schema:
		items = t
	case []*jsonschema.Schema:
		prefix, items = t, asSchema(c.AdditionalItems)
	}
	for _, sub := range prefix {
		f.prefix = append(f.prefix, s.fillerOf(sub))
	}
	f.items = s.fillerOf(items)
	return f
}

// defaultOf returns the default value of a schema: its own, or else the
// nearest one of the schemas that it refers to.
func (s *Schema) defaultOf(c *jsonschema.Schema) (any, bool) {
	for range maxSchemaChain {
		if c == nil {
			break
		}
		if def, ok := s.source(c)["default"]; ok {
			return def, true
		}
		c = c.Ref
	}
	return nil, false
}

// source returns the part of the schema document that a schema was compiled
// from, or nil for one that is not of this document or not an object.
func (s *Schema) source(c *jsonschema.Schema) map[string]any {
	ptr, ok := strings.CutPrefix(c.Location, s.loc+"#")
	if !ok {
		return nil
	}
	var cur any = s.root
	if ptr != "" {
		for _, tok := range strings.Split(ptr, "/")[1:] {
			tok, _ = neturl.PathUnescape(tok)
			tok = strings.ReplaceAll(strings.ReplaceAll(tok, "~1", "/"), "~0", "~")
			switch t := cur.(type) {
			case map[string]any:
				cur = t[tok]
			case []any:
				i, err := strconv.Atoi(tok)
				if err != nil || i < 0 || i >= len(t) {
					return nil
				}
				cur = t[i]
			default:
				return nil
			}
		}
	}
	m, _ := cur.(map[string]any)
	return m
}

// defaulter is the state of one default filling: what is left of its
// limits, and the error once one is reached.
type defaulter struct {
	bytes int
	steps int
	err   error
}

func newDefaulter() *defaulter {
	return &defaulter{bytes: maxDefaultBytes, steps: maxDefaultSteps}
}

// step takes work off the limit and reports whether it may be done.
func (d *defaulter) step(n int) bool {
	if d.steps -= n; d.steps < 0 && d.err == nil {
		d.err = ErrTooComplex
	}
	return d.err == nil
}

// jsonCost returns a lower bound of the size of the JSON encoding of v.
func jsonCost(v any) int {
	switch t := v.(type) {
	case map[string]any:
		n := 2
		for k, e := range t {
			n += len(k) + jsonCost(e)
		}
		return n
	case []any:
		n := 2
		for _, e := range t {
			n += jsonCost(e)
		}
		return n
	case string:
		return len(t) + 2
	default:
		return 1
	}
}

// checkDefaults validates every default value against the schema that
// declares it, so a kind can't fill in values that its own schema rejects.
func (s *Schema) checkDefaults() error {
	var errs []string
	// All the defaults together get the work of one document.
	s.meter.start()
	// The defaults filled into all default values together must stay in
	// the limits of one filling: a default that (through references) fills
	// in itself again grows without bound.
	d := newDefaulter()
	var walk func(schema map[string]any, ptr string)
	walk = func(schema map[string]any, ptr string) {
		if len(errs) >= maxErrors || d.err != nil {
			return
		}
		if def, ok := schema["default"]; ok {
			sub, err := s.compileAt(ptr)
			if err != nil {
				errs = append(errs, fmt.Sprintf("default at %s: %v", ptrOrRoot(ptr), err))
				return
			}
			if err := s.validate(sub, def); err != nil {
				errs = append(errs, fmt.Sprintf("default at %s: %v", ptrOrRoot(ptr), err))
			}
			if d.apply(s.fillerOf(sub), copyJSON(def), 0); d.err != nil {
				errs = append(errs, fmt.Sprintf("default at %s: the default values filled into the defaults of the schema "+
					"grow without bound (more than %d bytes) or take too much work; a default must not fill in itself through a reference",
					ptrOrRoot(ptr), maxDefaultBytes))
				return
			}
		}
		for _, key := range []string{"properties", "$defs", "definitions", "patternProperties"} {
			if m, ok := schema[key].(map[string]any); ok {
				for name, sub := range m {
					if sm, ok := sub.(map[string]any); ok {
						walk(sm, ptr+"/"+key+"/"+escapePointer(name))
					}
				}
			}
		}
		for _, key := range []string{"items", "additionalProperties", "additionalItems", "not"} {
			if sm, ok := schema[key].(map[string]any); ok {
				walk(sm, ptr+"/"+key)
			}
		}
		for _, key := range []string{"allOf", "anyOf", "oneOf", "prefixItems", "items"} {
			if list, ok := schema[key].([]any); ok {
				for i, sub := range list {
					if sm, ok := sub.(map[string]any); ok {
						walk(sm, fmt.Sprintf("%s/%s/%d", ptr, key, i))
					}
				}
			}
		}
	}
	walk(s.root, "")
	if len(errs) > 0 {
		sort.Strings(errs)
		return fmt.Errorf("invalid default values: %s", strings.Join(errs, "; "))
	}
	return nil
}

func ptrOrRoot(ptr string) string {
	if ptr == "" {
		return "/"
	}
	return ptr
}

func escapePointer(tok string) string {
	return strings.ReplaceAll(strings.ReplaceAll(tok, "~", "~0"), "/", "~1")
}

// ApplyDefaults fills in the default values of the schema that are missing
// in doc, in place. A default is filled in for a missing property of an
// object that exists; defaults of nested properties are then filled into
// the inserted value too. The entries of an object that are no declared
// property, and the items of a list, are filled in with the schemas that apply
// to them.
//
// What is filled in is limited: ErrDefaultsTooLarge is returned when the
// defaults add more than the size limit of an object to the document, and
// ErrTooComplex when it takes too much work. The document is then only partly
// filled in.
func (s *Schema) ApplyDefaults(doc map[string]any) error {
	d := newDefaulter()
	d.apply(s.filler, doc, 0)
	return d.err
}

func (d *defaulter) apply(f *filler, value any, depth int) {
	if f == nil || !d.step(1) {
		return
	}
	if depth > maxDefaultDepth {
		d.err = ErrTooComplex
		return
	}
	for _, sub := range f.same {
		d.apply(sub, value, depth+1)
	}

	switch v := value.(type) {
	case map[string]any:
		if !d.step(len(f.properties)) {
			return
		}
		for _, p := range f.properties {
			e, present := v[p.name]
			if !present {
				if !p.hasValue {
					continue
				}
				if d.bytes -= len(p.name) + jsonCost(p.value); d.bytes < 0 {
					d.err = ErrDefaultsTooLarge
				}
				if d.err != nil {
					return
				}
				e = copyJSON(p.value)
				v[p.name] = e
			}
			d.apply(p.filler, e, depth+1)
		}
		if len(f.patterns) == 0 && f.additional == nil {
			return
		}
		for name, e := range v {
			covered := false
			for _, p := range f.patterns {
				if !d.step(int(p.work(name))) {
					return
				}
				if p.Regexp.MatchString(name) {
					covered = true
					d.apply(p.filler, e, depth+1)
				}
			}
			if !covered && !f.property(name) {
				d.apply(f.additional, e, depth+1)
			}
		}
	case []any:
		for i, e := range v {
			if i < len(f.prefix) {
				d.apply(f.prefix[i], e, depth+1)
			} else {
				d.apply(f.items, e, depth+1)
			}
		}
	}
}

// copyJSON returns a deep copy of a JSON value.
func copyJSON(v any) any {
	switch t := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(t))
		for k, e := range t {
			m[k] = copyJSON(e)
		}
		return m
	case []any:
		s := make([]any, len(t))
		for i, e := range t {
			s[i] = copyJSON(e)
		}
		return s
	default:
		return v
	}
}
