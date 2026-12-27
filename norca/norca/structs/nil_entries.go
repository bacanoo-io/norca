// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"sync"
)

// The tag of a field that CheckNilEntries looks at: a part that must be there,
// and a list or a map in which a nil has a meaning.
const (
	nilTag         = "norca"
	nilTagRequired = "required"
	nilTagEntries  = "nil-entries"
)

// CheckNilEntries returns an error that names the first nil pointer in a list
// or a map of v, at any depth. The encoding of an RPC request can hold one,
// while the code that reads the lists of a job or a node counts on entries. Every
// request is checked before it is written to the Raft log and again when it is
// applied, where a nil pointer would end all servers.
//
// Only lists and maps of pointers are looked at: a nil pointer in a field is a
// part that was left out, and a nil in the configuration of a driver
// (map[string]any) is a value. Two tags change that for a field:
//
//   - `norca:"required"`: a pointer that must not be nil, such as the node of
//     a registration.
//   - `norca:"nil-entries"`: a list or a map whose nil entries have a meaning.
func CheckNilEntries(v any) error {
	if path, found := nilEntry(reflect.ValueOf(v)); found {
		return fmt.Errorf("empty entry: %s", path)
	}
	return nil
}

// nilEntry returns the path from v to the first nil entry below it. The path is
// put together on the way back, since there is almost never one.
func nilEntry(v reflect.Value) (path string, found bool) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			return nilEntry(v.Elem())
		}
	case reflect.Struct:
		for _, field := range nilFieldsOf(v.Type()) {
			value := v.Field(field.index)
			if field.required && value.IsNil() {
				return field.name, true
			}
			if below, found := nilEntry(value); found {
				return joinPath(field.name, below), true
			}
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			if below, found := nilEntryAt(v.Index(i)); found {
				return joinPath("["+strconv.Itoa(i)+"]", below), true
			}
		}
	case reflect.Map:
		for it := v.MapRange(); it.Next(); {
			if below, found := nilEntryAt(it.Value()); found {
				return joinPath("["+strconv.Quote(fmt.Sprint(it.Key()))+"]", below), true
			}
		}
	}
	return "", false
}

// nilEntryAt is nilEntry for the entry of a list or a map.
func nilEntryAt(v reflect.Value) (path string, found bool) {
	if v.Kind() == reflect.Pointer && v.IsNil() {
		return "", true
	}
	return nilEntry(v)
}

// joinPath returns the path of what is below a field or an entry.
func joinPath(path, below string) string {
	if below == "" || below[0] == '[' {
		return path + below
	}
	return path + "." + below
}

// nilField is a field of a struct that can hold a nil entry.
type nilField struct {
	index    int
	name     string
	required bool
}

// nilFields has the []nilField of the struct types that were checked.
var nilFields sync.Map

func nilFieldsOf(t reflect.Type) []nilField {
	if known, ok := nilFields.Load(t); ok {
		return known.([]nilField)
	}
	var fields []nilField
	for i := range t.NumField() {
		field := t.Field(i)
		tag := field.Tag.Get(nilTag)
		if !field.IsExported() || tag == nilTagEntries {
			continue
		}
		if tag == nilTagRequired || holdsEntries(field.Type, nil) {
			fields = append(fields, nilField{index: i, name: field.Name, required: tag == nilTagRequired})
		}
	}
	nilFields.Store(t, fields)
	return fields
}

// holdsEntries returns whether a value of the type can have a nil entry below it.
// above has the structs that the type is a part of, for a type that holds itself.
func holdsEntries(t reflect.Type, above []reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer:
		return holdsEntries(t.Elem(), above)
	case reflect.Slice, reflect.Array, reflect.Map:
		return t.Elem().Kind() == reflect.Pointer || holdsEntries(t.Elem(), above)
	case reflect.Struct:
		if slices.Contains(above, t) {
			return false
		}
		above = append(above, t)
		for i := range t.NumField() {
			field := t.Field(i)
			tag := field.Tag.Get(nilTag)
			if field.IsExported() && tag != nilTagEntries && (tag == nilTagRequired || holdsEntries(field.Type, above)) {
				return true
			}
		}
	}
	return false
}
