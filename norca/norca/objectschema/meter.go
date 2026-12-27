// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package objectschema

import (
	"errors"
	"regexp"
	"regexp/syntax"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	// maxWork is the work of one validation, and of the compilation of one
	// schema. A unit is a visit of a schema for a value, or something that
	// takes about as long (0.3 microseconds). A document of the size of a
	// custom object needs some hundred thousand at most.
	maxWork = 1 << 20

	// maxValueWork is the work that a schema may take for one value,
	// without the entries of the value. More is refused when the schema is
	// compiled, so that its author gets the error and not its users.
	maxValueWork = 10_000

	// maxSchemaChain is the number of schemas that may lead to each other
	// for one value. It bounds the stack of a validation.
	maxSchemaChain = 256

	// maxSchemaDepth is how deep the JSON of a schema may be nested. The
	// time of a compilation grows with the third power of it.
	maxSchemaDepth = 128
)

// ErrTooComplex is returned for a schema that needs too much work, by itself or
// for the document that it is used for.
var ErrTooComplex = errors.New("the schema is too complex: checking a value with it takes too much work; " +
	"reference the same schema less often from allOf, anyOf, oneOf and the like, and use shorter patterns and lists")

// meter limits the work of the validator library, which has no limit of its own
// and can't be stopped. The work is no question of the size: two references from
// each level to the next, of the schema or of the document, double it.
//
// The meter sits where the library checks the "format" of a value: it goes there
// on each visit of a schema, before it follows the schema any further. What the
// visit leads to is charged before it is done. Once nothing is left each visit
// fails at once, so the library comes to its end, and the result is dropped.
type meter struct {
	// lock is held for a validation: the library has no place for a state of
	// the caller, so the meter belongs to the compiled schema.
	lock sync.Mutex
	left int64

	// once tells that left is for all that the meter is used for, not for
	// each document.
	once bool

	// scale is the charge for a unit of work. The library keeps the path of
	// the value with each error, so a visit costs more in a deep document.
	scale int64

	watched map[*jsonschema.Schema]*watched

	// dynamic and unevaluated tell whether a schema has a dynamic reference
	// or keeps account of the entries that it evaluated.
	dynamic     bool
	unevaluated bool
}

// watched is what the meter knows of a schema.
type watched struct {
	// same are the schemas that a visit applies to the same value.
	same []*jsonschema.Schema

	// visit is the work of a visit, entry and item what comes to it for each
	// entry of an object and each item of a list, and prefix for a list.
	visit, entry, item, prefix int64

	// unique tells that the items of a list are compared with each other.
	unique bool

	// properties is the work of single properties with long lists of values.
	properties map[string]int64

	// total and chain are the work and the longest chain of schemas of a
	// visit and all that it leads to for the same value.
	total, chain     int64
	followed, inside bool
}

func newMeter() *meter {
	return &meter{left: maxWork, scale: 1, watched: map[*jsonschema.Schema]*watched{}}
}

// start gives the next document its work.
func (m *meter) start() {
	if !m.once {
		m.left = maxWork
	}
}

func (m *meter) exceeded() bool {
	return m.left < 0
}

// charge takes work off the limit and reports whether it may be done.
func (m *meter) charge(n int64) bool {
	if m.left >= 0 {
		m.left -= min(n, maxWork+1) * m.scale
	}
	return m.left >= 0
}

func (m *meter) weighDocument(doc any) {
	m.scale = 1 + int64(depth(doc))/16
}

// watch puts the meter into a compiled schema and all those that it leads to.
func (m *meter) watch(root *jsonschema.Schema) {
	var added []*jsonschema.Schema
	add := func(s *jsonschema.Schema) {
		if s != nil && m.watched[s] == nil {
			m.watched[s] = &watched{}
			added = append(added, s)
		}
	}
	add(root)
	for i := 0; i < len(added); i++ {
		s, w := added[i], m.watched[added[i]]
		m.dynamic = m.dynamic || s.DynamicRef != nil
		m.unevaluated = m.unevaluated || s.UnevaluatedProperties != nil || s.UnevaluatedItems != nil
		w.measure(s)
		for _, sub := range subschemas(s) {
			add(sub)
		}

		format := s.Format
		metered := &jsonschema.Format{Validate: func(v any) error {
			if !m.charge(w.work(v, m.unevaluated)) {
				return ErrTooComplex
			}
			if format != nil {
				return format.Validate(v)
			}
			return nil
		}}
		if format != nil {
			metered.Name = format.Name
		}
		s.Format = metered
	}
}

// measure works out what a visit of the schema costs.
func (w *watched) measure(s *jsonschema.Schema) {
	w.same = sameValue(s)
	names := len(s.Required)
	for _, required := range s.DependentRequired {
		names += len(required)
	}
	for _, d := range s.Dependencies {
		if required, ok := d.([]string); ok {
			names += len(required)
		}
	}
	w.visit = int64(names)/16 + sumFirst(w.same)

	w.entry = 1 + sumFirst([]*jsonschema.Schema{s.PropertyNames, s.UnevaluatedProperties, asSchema(s.AdditionalProperties)})
	for _, sub := range s.PatternProperties {
		w.entry += first(sub)
	}
	w.item = 1 + sumFirst([]*jsonschema.Schema{s.Contains, s.Items2020, s.UnevaluatedItems, asSchema(s.Items), asSchema(s.AdditionalItems)})
	w.prefix = sumFirst(s.PrefixItems)
	if items, ok := s.Items.([]*jsonschema.Schema); ok {
		w.prefix += sumFirst(items)
	}
	if len(s.Properties) > 0 {
		w.entry++
	}
	for name, sub := range s.Properties {
		if n := first(sub); n > 1 {
			if w.properties == nil {
				w.properties = map[string]int64{}
			}
			w.properties[name] = n
		}
	}
	w.unique = s.UniqueItems
}

// work returns the work of a visit of the schema for a value: what the library
// does before it comes to the meter again.
func (w *watched) work(v any, unevaluated bool) int64 {
	n := w.visit
	var entries int64
	switch t := v.(type) {
	case map[string]any:
		entries = int64(len(t))
		n += entries * w.entry
		if len(w.properties) <= len(t) {
			for name, c := range w.properties {
				if _, ok := t[name]; ok {
					n += c
				}
			}
		} else {
			for name := range t {
				n += w.properties[name]
			}
		}
	case []any:
		entries = int64(len(t))
		n += entries*w.item + w.prefix
		if w.unique {
			// Up to 20 items are compared one with each other, more by
			// their hash.
			times := entries
			if times > 20 {
				times = 2
			}
			n += weight(t) * times / 16
		}
	case string:
		n += int64(len(t)) / 256
	}
	if unevaluated {
		n += entries * int64(len(w.same)) / 4
	}
	return n
}

// sameValue returns the schemas that a schema applies to the same value.
func sameValue(s *jsonschema.Schema) []*jsonschema.Schema {
	var out []*jsonschema.Schema
	add := func(subs ...*jsonschema.Schema) {
		for _, sub := range subs {
			if sub != nil {
				out = append(out, sub)
			}
		}
	}
	add(s.Ref, s.RecursiveRef, s.Not, s.If, s.Then, s.Else)
	if s.DynamicRef != nil {
		add(s.DynamicRef.Ref)
	}
	add(s.AllOf...)
	add(s.AnyOf...)
	add(s.OneOf...)
	for _, sub := range s.DependentSchemas {
		add(sub)
	}
	for _, d := range s.Dependencies {
		add(asSchema(d))
	}
	return out
}

// subschemas returns all the schemas that a schema leads to. Some are nil.
func subschemas(s *jsonschema.Schema) []*jsonschema.Schema {
	out := append(sameValue(s), s.PropertyNames, s.UnevaluatedProperties, s.Contains, s.Items2020, s.UnevaluatedItems,
		s.ContentSchema, asSchema(s.AdditionalProperties), asSchema(s.Items), asSchema(s.AdditionalItems))
	for _, sub := range s.Properties {
		out = append(out, sub)
	}
	for _, sub := range s.PatternProperties {
		out = append(out, sub)
	}
	if items, ok := s.Items.([]*jsonschema.Schema); ok {
		out = append(out, items...)
	}
	return append(out, s.PrefixItems...)
}

func asSchema(v any) *jsonschema.Schema {
	s, _ := v.(*jsonschema.Schema)
	return s
}

// first returns the work of the library on a schema before it comes to the
// meter: it compares the value with those of const and enum.
func first(s *jsonschema.Schema) int64 {
	var n int64
	if s.Enum != nil {
		n += weight(s.Enum.Values)
	}
	if s.Const != nil {
		n += weight(*s.Const)
	}
	return 1 + n/16
}

func sumFirst(schemas []*jsonschema.Schema) int64 {
	var n int64
	for _, s := range schemas {
		if s != nil {
			n += first(s)
		}
	}
	return n
}

// checkSchemas refuses schemas that need too much work for a single value,
// whatever is in it.
func (m *meter) checkSchemas() error {
	for s := range m.watched {
		if total, chain := m.follow(s); total > maxValueWork || chain > maxSchemaChain {
			return ErrTooComplex
		}
	}
	return nil
}

// follow returns the work of a visit of the schema and of all that follow from
// it for the same value, and the longest chain of them. Each schema is looked at
// once. References in a circle count once: the library finds them.
func (m *meter) follow(s *jsonschema.Schema) (total, chain int64) {
	w := m.watched[s]
	if w.followed || w.inside {
		return w.total, w.chain
	}
	w.inside = true
	total = w.visit
	for _, sub := range w.same {
		t, c := m.follow(sub)
		total = min(total+t, maxValueWork+1)
		chain = max(chain, c)
	}
	w.total, w.chain = total, chain+1
	w.followed = true
	return w.total, w.chain
}

// weight returns the work of comparing or hashing a value, in sixteenths of a
// unit. The library converts numbers for it, which takes the longest.
func weight(v any) int64 {
	switch t := v.(type) {
	case map[string]any:
		n := int64(1)
		for k, e := range t {
			n += 1 + int64(len(k))/16 + weight(e)
		}
		return n
	case []any:
		n := int64(1)
		for _, e := range t {
			n += weight(e)
		}
		return n
	case string:
		return 1 + int64(len(t))/16
	case nil, bool:
		return 1
	default:
		return 16
	}
}

// depth returns how deep a JSON value is nested.
func depth(v any) int {
	n := 0
	switch t := v.(type) {
	case map[string]any:
		for _, e := range t {
			n = max(n, depth(e))
		}
	case []any:
		for _, e := range t {
			n = max(n, depth(e))
		}
	default:
		return 0
	}
	return n + 1
}

// meteredRegexp is a pattern of a schema.
type meteredRegexp struct {
	*regexp.Regexp
	meter *meter
	size  int64
}

func (r *meteredRegexp) MatchString(s string) bool {
	return r.meter.charge(r.work(s)) && r.Regexp.MatchString(s)
}

// work returns the work of matching a string.
func (r *meteredRegexp) work(s string) int64 {
	return 1 + int64(len(s))*(r.size+8)/256
}

// compileRegexp compiles a pattern. A short one can compile to millions of
// instructions, so its size is found out first.
func (m *meter) compileRegexp(expr string) (jsonschema.Regexp, error) {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return nil, err
	}
	size, classes := regexpSize(re)
	if !m.charge(4 * (size + classes)) {
		return nil, ErrTooComplex
	}
	compiled, err := regexp.Compile(expr)
	if err != nil {
		return nil, err
	}
	return &meteredRegexp{Regexp: compiled, meter: m, size: size}, nil
}

// regexpSize returns about how many instructions an expression compiles to, and
// the size of its character classes, which repeated instructions share.
func regexpSize(re *syntax.Regexp) (size, classes int64) {
	for _, sub := range re.Sub {
		s, c := regexpSize(sub)
		size += s
		classes += c
	}
	switch re.Op {
	case syntax.OpLiteral:
		size = int64(len(re.Rune))
	case syntax.OpCharClass:
		size, classes = 1, int64(len(re.Rune))/4
	case syntax.OpRepeat:
		// x{2,5} is xx(x(x(x)?)?)?, and x{2,} is xx+.
		n := max(re.Min, 1)
		if re.Max > re.Min {
			n = re.Max
		}
		size = int64(n) * (size + 1)
	default:
		size++
	}
	return size, classes
}
