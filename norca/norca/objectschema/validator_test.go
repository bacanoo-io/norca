// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package objectschema

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

// levels returns a schema of n levels, each of which refers twice to the next.
func levels(n int, last string) string {
	var b strings.Builder
	b.WriteString(`{"$ref":"#/$defs/l0","$defs":{`)
	for i := range n {
		fmt.Fprintf(&b, `"l%d":{"allOf":[{"$ref":"#/$defs/l%d"},{"$ref":"#/$defs/l%d"}]},`, i, i+1, i+1)
	}
	fmt.Fprintf(&b, `"l%d":%s}}`, n, last)
	return b.String()
}

// nested returns a document with n objects in each other, under the key "a".
func nested(n int) map[string]any {
	doc := map[string]any{}
	for range n {
		doc = map[string]any{"a": doc}
	}
	return doc
}

// soon runs f and fails the test when it takes longer than the work limit
// allows on a slow machine.
func soon(t *testing.T, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("still running after 20s")
		return nil
	}
}

// joined returns n values of the format, each with its number, with commas.
func joined(n int, format string) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf(format, i)
	}
	return strings.Join(parts, ",")
}

func TestCompileValidator_TooComplex(t *testing.T) {
	for _, tc := range []struct {
		name, schema, err string
	}{
		{"doubling references", levels(30, `{"type":"object"}`), "too complex"},
		{"doubling references that fail", levels(30, `{"type":"string"}`), "too complex"},
		{"long chain of references", `{"$ref":"#/$defs/l0","$defs":{` +
			joined(1000, `"l%[1]d":{"title":"%[1]d","$ref":"#/$defs/next%[1]d"},"next%[1]d":{}`) + `}}`, ""},
		{"nesting", strings.Repeat(`{"not":`, 3000) + `{}` + strings.Repeat(`}`, 3000), "nested deeper than"},
		{"patterns", `{"properties":{` + joined(2500, `"%d":{"pattern":".{999}"}`) + `}}`, "too complex"},
		{"one pattern", `{"pattern":"` + strings.Repeat(".{999}", 2000) + `"}`, "too complex"},
		{"patterns to read", `{"properties":{` + joined(60, `"%d":{"pattern":"`+strings.Repeat(`\\pC|`, 300)+`"}`) + `}}`, "too complex"},
		{"one pattern to read", `{"pattern":"` + strings.Repeat(`\\pC|`, 400) + `"}`, "too complex to read"},
		{"number out of range", `{"minimum":1e2000000}`, "out of range"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := soon(t, func() error {
				_, err := CompileValidator("x", tc.schema)
				return err
			})
			if tc.err == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.err)
		})
	}

	t.Run("chain of references in a row", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(`{"$ref":"#/$defs/l0","$defs":{"l2000":{}`)
		for i := range 2000 {
			fmt.Fprintf(&b, `,"l%d":{"$ref":"#/$defs/l%d"}`, i, i+1)
		}
		_, err := CompileValidator("x", b.String()+`}}`)
		must.ErrorContains(t, err, "too complex")
	})
}

// The errors of a schema with many mistakes have a limited length.
func TestCompileValidator_ErrorLength(t *testing.T) {
	_, err := CompileValidator("x", `{"allOf":[`+joined(3000, `{"type":%d}`)+`]}`)
	must.Error(t, err)
	must.Less(t, 5000, len(err.Error()))
}

// A small schema with a small document must not keep a server busy, whatever
// keyword leads from one level to the next.
func TestValidator_WorkLimit(t *testing.T) {
	const twice = `[{"$ref":"#/$defs/n"},{"$ref":"#/$defs/n"}]`
	tree := func(keywords string) string {
		return `{"$ref":"#/$defs/n","$defs":{"n":` + keywords + `}}`
	}
	list := func(n int, v any) map[string]any {
		l := make([]any, n)
		for i := range l {
			l[i] = v
		}
		return map[string]any{"l": l}
	}
	lists := any([]any{})
	for range 60 {
		lists = []any{lists}
	}

	for _, tc := range []struct {
		name   string
		schema string
		doc    any
	}{
		{"properties", tree(`{"properties":{"a":{"allOf":` + twice + `}}}`), nested(60)},
		{"failing leaf", tree(`{"required":["a"],"properties":{"a":{"allOf":` + twice + `}}}`), nested(60)},
		{"below not", `{"not":{"$ref":"#/$defs/n"},"$defs":{"n":{"required":["a"],"properties":{"a":{"anyOf":` + twice + `}}}}}`, nested(60)},
		{"older draft", `{"$schema":"http://json-schema.org/draft-07/schema#","not":{"$ref":"#/definitions/n"},"definitions":{"n":{` +
			`"required":["a"],"properties":{"a":{"dependencies":{"a":{"$ref":"#/definitions/n"},"b":{"$ref":"#/definitions/n"}}}}}}}`,
			func() any {
				d := map[string]any{"b": 1.0}
				for range 60 {
					d = map[string]any{"a": d, "b": 1.0}
				}
				return d
			}()},
		{"patterns of names", tree(`{"properties":{"a":{"$ref":"#/$defs/n"}},"patternProperties":{"a":{"$ref":"#/$defs/n"}}}`), nested(60)},
		{"additional and unevaluated", tree(`{"allOf":[{"additionalProperties":{"$ref":"#/$defs/n"}},{"additionalProperties":{"$ref":"#/$defs/n"}}]}`), nested(60)},
		{"items and contains", tree(`{"items":{"$ref":"#/$defs/n"},"contains":{"$ref":"#/$defs/n"}}`), lists},
		{"dynamic references", `{"$id":"https://a.invalid/r","$ref":"#/$defs/n","$defs":{"n":{"$dynamicAnchor":"n",` +
			`"properties":{"a":{"allOf":[{"$dynamicRef":"#n"},{"$dynamicRef":"#n"}]}}}}}`, nested(60)},
		{"dynamic target that nothing refers to", `{"$id":"https://a.invalid/r","$ref":"b","$defs":{` +
			`"mine":{"$dynamicAnchor":"n","properties":{"a":{"allOf":[{"$ref":"b"},{"$ref":"b"}]}}},` +
			`"b":{"$id":"b","$dynamicRef":"#n","$defs":{"d":{"$dynamicAnchor":"n"}}}}}`, nested(60)},
		{"long enum", `{"properties":{"l":{"items":{"enum":[` + joined(5000, `%d`) + `]}}}}`, list(20000, -1.0)},
		{"many types", `{"properties":{"l":{"items":{"allOf":[` + joined(3000, `{"type":"string","title":"%d"}`) + `]}}}}`, list(20000, 1.0)},
		{"many names", `{"properties":{"l":{"items":{"required":[` + joined(10000, `"%d"`) + `]}}}}`, list(20000, map[string]any{})},
		{"heavy pattern", `{"properties":{"s":{"pattern":"(a?){900}(a?){900}(a?){900}b"}}}`, map[string]any{"s": strings.Repeat("a", 2_000_000)}},
		{"unique lists", `{"properties":{"l":{"allOf":[` + joined(2000, `{"title":"%d","uniqueItems":true}`) + `]}}}`,
			func() any {
				l := make([]any, 20000)
				for i := range l {
					l[i] = float64(i)
				}
				return map[string]any{"l": l}
			}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := soon(t, func() error {
				v, err := CompileValidator("x", tc.schema)
				if err != nil {
					return fmt.Errorf("compile: %w", err)
				}
				return v.Validate(tc.doc)
			})
			must.ErrorIs(t, err, ErrTooComplex)
		})
	}
}

// The limits are far from what people write.
func TestValidator_OrdinarySchemas(t *testing.T) {
	numbers := make([]any, 100_000)
	for i := range numbers {
		numbers[i] = float64(i)
	}
	servers := make([]any, 3000)
	for i := range servers {
		servers[i] = map[string]any{"name": fmt.Sprintf("web-%d", i), "country": "HU", "port": 8080.0}
	}
	deep := any(map[string]any{"value": 1.0})
	for range 12 {
		deep = map[string]any{"op": "and", "args": []any{deep}}
	}
	embedded := map[string]any{"type": "object"}
	for range 15 {
		embedded = map[string]any{"type": "object", "properties": map[string]any{"a": embedded, "b": map[string]any{"type": "string"}}}
	}

	for _, tc := range []struct {
		name   string
		schema string
		doc    any
	}{
		{"long list", `{"properties":{"l":{"uniqueItems":true,"items":{"$ref":"#/$defs/n"}}},"$defs":{"n":{"type":"integer","minimum":0}}}`,
			map[string]any{"l": numbers}},
		{"many objects", `{"properties":{"l":{"items":{"$ref":"#/$defs/s"}}},"$defs":{"s":{"type":"object","additionalProperties":false,` +
			`"required":["name"],"properties":{"name":{"type":"string","pattern":"^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$"},` +
			`"country":{"enum":["HU",` + joined(250, `"C%d"`) + `]},"port":{"type":"integer","maximum":65535}}}}}`,
			map[string]any{"l": servers}},
		{"tree with alternatives", `{"$ref":"#/$defs/e","$defs":{"e":{"oneOf":[` +
			`{"required":["value"],"properties":{"value":{"type":"number"}}},` +
			`{"required":["op"],"properties":{"op":{"const":"and"},"args":{"items":{"$ref":"#/$defs/e"}}}},` +
			`{"required":["op"],"properties":{"op":{"const":"or"},"args":{"items":{"$ref":"#/$defs/e"}}}}]}}}`, deep},
		{"list of a tree", `{"properties":{"a":{"$ref":"#"}}}`, nested(1000)},
		{"schema of JSON schemas", `{"properties":{"schema":{"$ref":"https://json-schema.org/draft/2020-12/schema"}}}`,
			map[string]any{"schema": embedded}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := CompileValidator("x", tc.schema)
			must.NoError(t, err)
			for range 3 { // the limit is for one document
				must.NoError(t, v.Validate(tc.doc))
			}
		})
	}
}

// A schema that refers to itself without going into the value is an error of
// each document, not an endless loop.
func TestValidator_ReferencesInACircle(t *testing.T) {
	v, err := CompileValidator("x", `{"$ref":"#/$defs/a","$defs":{"a":{"allOf":[{"$ref":"#/$defs/b"}]},"b":{"$ref":"#/$defs/a"}}}`)
	must.NoError(t, err)
	err = v.Validate(map[string]any{})
	must.ErrorContains(t, err, "cycle")
	must.False(t, errors.Is(err, ErrTooComplex))
}

func TestValidator_Concurrent(t *testing.T) {
	v, err := CompileValidator("x", `{"properties":{"a":{"$ref":"#"},"s":{"pattern":"^b*$","format":"date"}}}`)
	must.NoError(t, err)
	errs := make(chan error, 16)
	for range cap(errs) {
		go func() {
			doc := nested(100)
			doc["s"] = "bbb"
			errs <- v.Validate(doc)
		}()
	}
	for range cap(errs) {
		must.NoError(t, <-errs)
	}
}

func TestValidator_ErrorLength(t *testing.T) {
	v, err := CompileValidator("x", `{"items":{"enum":["`+strings.Repeat("ab", 20000)+`"]}}`)
	must.NoError(t, err)
	err = v.Validate(make([]any, 5000))
	must.ErrorContains(t, err, "value must be")
	must.Less(t, 20000, len(err.Error()))
}
