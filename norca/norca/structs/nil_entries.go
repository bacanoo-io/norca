// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"reflect"
	"strconv"
)

// CheckNilEntries returns an error that names the first nil pointer in a list
// or a map of v, at any depth. The encoding of an RPC request can hold one,
// while the code that reads the lists of a job or a node counts on entries.
//
// It is for data whose lists have no nil by design, as a job and a node. An
// allocation has one for each task without a lifecycle.
//
// Only lists and maps of pointers are looked at: a nil pointer in a field is a
// part that was left out, and a nil in the configuration of a driver
// (map[string]any) is a value.
func CheckNilEntries(v any) error {
	if path := nilEntry(reflect.ValueOf(v), ""); path != "" {
		return fmt.Errorf("empty entry: %s", path)
	}
	return nil
}

// nilEntry returns the path of the first nil entry below v, which is at path,
// or "".
func nilEntry(v reflect.Value, path string) string {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			return nilEntry(v.Elem(), path)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			field := v.Type().Field(i)
			if !field.IsExported() || !holdsEntries(field.Type) {
				continue
			}
			name := field.Name
			if path != "" {
				name = path + "." + name
			}
			if found := nilEntry(v.Field(i), name); found != "" {
				return found
			}
		}
	case reflect.Slice, reflect.Array:
		if !holdsEntries(v.Type().Elem()) {
			return ""
		}
		for i := range v.Len() {
			if found := nilEntryAt(v.Index(i), path+"["+strconv.Itoa(i)+"]"); found != "" {
				return found
			}
		}
	case reflect.Map:
		if !holdsEntries(v.Type().Elem()) {
			return ""
		}
		for it := v.MapRange(); it.Next(); {
			if found := nilEntryAt(it.Value(), fmt.Sprintf("%s[%q]", path, fmt.Sprint(it.Key()))); found != "" {
				return found
			}
		}
	}
	return ""
}

// nilEntryAt is nilEntry for the entry of a list or a map.
func nilEntryAt(v reflect.Value, path string) string {
	if v.Kind() == reflect.Pointer && v.IsNil() {
		return path
	}
	return nilEntry(v, path)
}

// holdsEntries returns whether a value of the type can be a nil entry or
// have one below it, to skip the strings, numbers and bytes.
func holdsEntries(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.Struct, reflect.Slice, reflect.Array, reflect.Map:
		return true
	}
	return false
}
