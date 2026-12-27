// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package objectschema compiles the JSON Schemas of custom object kinds,
// validates objects against them and fills in their default values.
//
// The schema describes the document {"spec": ..., "status": ...} of an
// object. Validation uses github.com/santhosh-tekuri/jsonschema (draft
// 2020-12 by default; the schema may declare an older draft with $schema).
// Schemas must be self-contained: references to other documents are never
// loaded, only references inside the schema ("#/$defs/...") work.
package objectschema

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Schema is a compiled object kind schema.
type Schema struct {
	*Validator

	// filler fills in the default values.
	filler *filler

	// root and fillers are used to compile the schema: its document, which
	// has the default values in the form of the objects that they are filled
	// into, and the fillers of the schemas in it.
	root    map[string]any
	fillers map[*jsonschema.Schema]*filler
}

// Compile compiles the JSON Schema document of the kind identified by
// group and kind.
func Compile(group, kind, doc string) (*Schema, error) {
	return compile(fmt.Sprintf("https://objectkinds.norca.invalid/%s/%s.json", group, kind), doc, newMeter())
}

// CompileDocument compiles a JSON Schema document that is not the schema of
// an object kind, such as the variables schema of a pack. name identifies
// the document in references.
func CompileDocument(name, doc string) (*Schema, error) {
	return compile(documentLocation(name), doc, newMeter())
}

// Batch compiles schemas that belong together, such as those of one request.
// All their documents and default values together get the work of a single one.
type Batch struct {
	meter *meter
}

func NewBatch() *Batch {
	m := newMeter()
	m.once = true
	return &Batch{meter: m}
}

// CompileDocument compiles a schema like the function of the same name.
func (b *Batch) CompileDocument(name, doc string) (*Schema, error) {
	return compile(documentLocation(name), doc, b.meter)
}

func compile(loc, doc string, m *meter) (*Schema, error) {
	root, err := structs.DecodeObjectMap([]byte(doc))
	if err != nil {
		return nil, fmt.Errorf("schema is not a JSON object: %v", err)
	}
	if root == nil {
		return nil, errors.New("schema is not a JSON object")
	}

	v, err := compileValidator(loc, doc, m)
	if err != nil {
		return nil, err
	}
	s := &Schema{Validator: v, root: root, fillers: map[*jsonschema.Schema]*filler{}}
	s.filler = s.fillerOf(v.compiled)
	if err := s.checkDefaults(); err != nil {
		return nil, err
	}
	s.compiler, s.root, s.fillers = nil, nil, nil
	return s, nil
}

// Validate validates the object document {"spec": ..., "status": ...}.
func (s *Schema) Validate(doc map[string]any) error {
	return s.Validator.Validate(doc)
}

// ValidateValue validates any value that has a JSON encoding. The value is
// normalized through its JSON encoding first, so that Go values such as
// []string or integer types validate like the JSON they encode to.
func (s *Schema) ValidateValue(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("value has no JSON encoding: %v", err)
	}
	doc, err := DecodeJSON(string(b))
	if err != nil {
		return err
	}
	return s.Validator.Validate(doc)
}
