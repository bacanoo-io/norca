// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package objectschema

import (
	"encoding/json"
	"errors"
	"fmt"
	neturl "net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

const (
	// maxErrors is the maximum number of validation errors reported.
	maxErrors = 10

	// maxDescribed is the number of validation errors that are turned into
	// text, to find the ones to report.
	maxDescribed = 1000

	// maxErrorLength bounds the text of one error. An error can quote the
	// schema or the document.
	maxErrorLength = 1024
)

// Validator is a compiled JSON Schema. The schemas and the documents come from
// users, so the work of compiling and of validating is limited (see meter). It
// is safe for concurrent use.
type Validator struct {
	loc      string
	compiled *jsonschema.Schema
	meter    *meter

	// compiler is dropped once the schema is compiled.
	compiler *jsonschema.Compiler
}

// noLoader refuses to load any document, so a schema can't make the server
// read files or fetch URLs.
type noLoader struct{}

func (noLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("loading %q is not allowed, schemas must be self-contained", url)
}

// CompileValidator compiles a JSON Schema document. name identifies the
// document in references. Without "$schema" it is JSON Schema draft 2020-12.
func CompileValidator(name, doc string) (*Validator, error) {
	v, err := compileValidator(documentLocation(name), doc, newMeter())
	if err != nil {
		return nil, err
	}
	v.compiler = nil
	return v, nil
}

func documentLocation(name string) string {
	return "https://schemas.norca.invalid/" + neturl.PathEscape(name) + ".json"
}

func compileValidator(loc, doc string, m *meter) (*Validator, error) {
	parsed, err := DecodeJSON(doc)
	if err != nil {
		return nil, fmt.Errorf("failed to parse schema: %v", err)
	}
	if depth(parsed) > maxSchemaDepth {
		return nil, fmt.Errorf("invalid schema: it is nested deeper than %d levels", maxSchemaDepth)
	}

	v := &Validator{compiler: jsonschema.NewCompiler(), loc: loc, meter: m}
	v.compiler.DefaultDraft(jsonschema.Draft2020)
	v.compiler.UseLoader(noLoader{})
	v.compiler.UseRegexpEngine(v.meter.compileRegexp)
	if err := v.compiler.AddResource(loc, parsed); err != nil {
		return nil, v.compileError(err)
	}
	if v.compiled, err = v.compileAt(""); err != nil {
		return nil, err
	}
	// The target of a dynamic reference may be a schema that no other
	// reference leads to.
	if v.meter.dynamic {
		for _, ptr := range dynamicAnchors(parsed, "", nil) {
			// The pointer may also lead into a value that only looks like
			// a schema.
			_, _ = v.compileAt(ptr)
		}
		if v.meter.exceeded() {
			return nil, v.compileError(nil)
		}
	}
	if err := v.meter.checkSchemas(); err != nil {
		return nil, fmt.Errorf("invalid schema: %w", err)
	}
	return v, nil
}

// compileAt returns the compiled schema at a JSON pointer of the document.
func (v *Validator) compileAt(ptr string) (*jsonschema.Schema, error) {
	s, err := v.compiler.Compile(v.loc + "#" + (&neturl.URL{Fragment: ptr}).EscapedFragment())
	if err != nil {
		return nil, v.compileError(err)
	}
	v.meter.watch(s)
	return s, nil
}

func (v *Validator) compileError(err error) error {
	if v.meter.exceeded() {
		return fmt.Errorf("invalid schema: %w", ErrTooComplex)
	}
	return fmt.Errorf("invalid schema: %s", shorten(err.Error(), 4*maxErrorLength))
}

// Validate validates a document in the form of encoding/json. It fails with
// ErrTooComplex when checking the document takes too much work.
func (v *Validator) Validate(doc any) error {
	v.meter.lock.Lock()
	defer v.meter.lock.Unlock()
	v.meter.start()
	return v.validate(v.compiled, doc)
}

// validate validates a document with what is left of the work limit.
func (v *Validator) validate(s *jsonschema.Schema, doc any) error {
	v.meter.weighDocument(doc)
	err := s.Validate(doc)
	if v.meter.exceeded() {
		return ErrTooComplex
	}
	return describe(err)
}

// DecodeJSON decodes a JSON text for Validate. Its numbers are in the range and
// have the precision of 64 bits: the library calculates with all the digits of a
// number, and an exponent of a few characters makes millions of them.
func DecodeJSON(text string) (any, error) {
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(text))
	if err != nil {
		return nil, err
	}
	return limitNumbers(v)
}

func limitNumbers(v any) (any, error) {
	var err error
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			if t[k], err = limitNumbers(e); err != nil {
				return nil, err
			}
		}
	case []any:
		for i, e := range t {
			if t[i], err = limitNumbers(e); err != nil {
				return nil, err
			}
		}
	case json.Number:
		f, err := t.Float64()
		if err != nil {
			return nil, fmt.Errorf("the number %.40s is out of range", t)
		}
		if len(t) > 20 || strings.ContainsAny(string(t), "eE") {
			return json.Number(strconv.FormatFloat(f, 'g', -1, 64)), nil
		}
	}
	return v, nil
}

// dynamicAnchors appends the JSON pointers of the schemas with a
// "$dynamicAnchor" to ptrs.
func dynamicAnchors(v any, ptr string, ptrs []string) []string {
	switch t := v.(type) {
	case map[string]any:
		if _, ok := t["$dynamicAnchor"].(string); ok {
			ptrs = append(ptrs, ptr)
		}
		for k, e := range t {
			ptrs = dynamicAnchors(e, ptr+"/"+escapePointer(k), ptrs)
		}
	case []any:
		for i, e := range t {
			ptrs = dynamicAnchors(e, fmt.Sprintf("%s/%d", ptr, i), ptrs)
		}
	}
	return ptrs
}

// describe turns a validation error into a one-line error listing the
// failing locations.
func describe(err error) error {
	if err == nil {
		return nil
	}
	var verr *jsonschema.ValidationError
	if !errors.As(err, &verr) {
		return err
	}

	printer := message.NewPrinter(language.English)
	var msgs []string
	more := false
	var walk func(e *jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		if len(msgs) >= maxDescribed {
			more = true
			return
		}
		if len(e.Causes) > 0 {
			for _, c := range e.Causes {
				walk(c)
			}
			return
		}
		loc := "/" + strings.Join(e.InstanceLocation, "/")
		msgs = append(msgs, fmt.Sprintf("at %s: %s", shorten(loc, maxErrorLength),
			shorten(e.ErrorKind.LocalizedString(printer), maxErrorLength)))
	}
	walk(verr)
	sort.Strings(msgs)
	msgs = dedupe(msgs)
	switch n := len(msgs) - maxErrors; {
	case n > 0 && more:
		msgs = append(msgs[:maxErrors], fmt.Sprintf("and more than %d more errors", n))
	case n > 0:
		msgs = append(msgs[:maxErrors], fmt.Sprintf("and %d more errors", n))
	}
	return errors.New(strings.Join(msgs, "; "))
}

// shorten cuts a text to at most n bytes.
func shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "..."
}

func dedupe(sorted []string) []string {
	out := sorted[:0]
	for i, s := range sorted {
		if i == 0 || s != sorted[i-1] {
			out = append(out, s)
		}
	}
	return out
}
