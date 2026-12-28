// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// fillValue gives every exported field of v, and what it points to, a value
// that is not the zero value. An opaque value (any) becomes a text. The types
// in leaves stay empty: they are checked elsewhere, or are not copied.
func fillValue(v reflect.Value, leaves ...reflect.Type) {
	for _, leaf := range leaves {
		if v.Type() == leaf {
			return
		}
	}
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillValue(v.Elem(), leaves...)
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			v.Set(reflect.ValueOf(time.Unix(1000, 0).UTC()))
			return
		}
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fillValue(v.Field(i), leaves...)
			}
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillValue(v.Index(0), leaves...)
	case reflect.Map:
		key, value := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fillValue(key, leaves...)
		fillValue(value, leaves...)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(key, value)
	case reflect.Interface:
		v.Set(reflect.ValueOf("value"))
	case reflect.String:
		v.SetString("value")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1)
	}
}

// sharedParts returns the paths of the maps, slices and pointers that a and b,
// two values of one type with the same content, have in common: a write to one
// of these in a is seen in b.
func sharedParts(path string, a, b reflect.Value) []string {
	var out []string
	switch a.Kind() {
	case reflect.Pointer:
		if a.IsNil() || b.IsNil() {
			return nil
		}
		// All pointers to a type without a size may be the same.
		if a.Pointer() == b.Pointer() && a.Type().Elem().Size() > 0 {
			return []string{path}
		}
		return sharedParts(path, a.Elem(), b.Elem())
	case reflect.Struct:
		if a.Type() == reflect.TypeFor[time.Time]() {
			return nil
		}
		for i := range a.NumField() {
			out = append(out, sharedParts(path+"."+a.Type().Field(i).Name, a.Field(i), b.Field(i))...)
		}
	case reflect.Slice:
		if a.Len() == 0 || b.Len() == 0 {
			return nil
		}
		if a.Pointer() == b.Pointer() {
			return []string{path}
		}
		for i := range min(a.Len(), b.Len()) {
			out = append(out, sharedParts(fmt.Sprintf("%s[%d]", path, i), a.Index(i), b.Index(i))...)
		}
	case reflect.Map:
		if a.IsNil() || b.IsNil() {
			return nil
		}
		if a.Pointer() == b.Pointer() {
			return []string{path}
		}
		for _, key := range a.MapKeys() {
			if value := b.MapIndex(key); value.IsValid() {
				out = append(out, sharedParts(fmt.Sprintf("%s[%v]", path, key), a.MapIndex(key), value)...)
			}
		}
	}
	return out
}

// Who takes a copy of an object of the state store may change all of it: the
// copy has every field, and shares no map, slice or pointer with the original.
func TestCopy_SharesNothing(t *testing.T) {
	ci.Parallel(t)

	// The copy of an allocation is a matter of its own. The allocations of a
	// plugin are never stored: they are made for each answer.
	leaves := []reflect.Type{reflect.TypeFor[Allocation](), reflect.TypeFor[AllocListStub]()}
	known := map[string][]string{
		"CSIPlugin": {"CSIPlugin.Allocations[0]"},
	}

	for _, object := range []any{
		&ACLRole{}, &ACLAuthMethod{}, &ACLBindingRule{},
		&CSIVolume{}, &CSIPlugin{}, &CSIInfo{}, &CSIVolumeNodeUsage{}, &TaskCSIPluginConfig{},
		&VolumeRequest{}, &VolumeMount{}, &ClientHostVolumeConfig{},
		&Service{}, &ServiceRegistration{}, &ServiceLookup{}, &ServiceIntention{},
		&RootKeyMeta{}, &VariableEncrypted{}, &VariableDecrypted{},
	} {
		original := reflect.ValueOf(object)
		name := original.Type().Elem().Name()
		t.Run(name, func(t *testing.T) {
			fillValue(original.Elem(), leaves...)
			copied := original.MethodByName("Copy").Call(nil)[0]
			if copied.Kind() != reflect.Pointer {
				p := reflect.New(copied.Type())
				p.Elem().Set(copied)
				copied = p
			}
			must.True(t, reflect.DeepEqual(original.Interface(), copied.Interface()), must.Sprintf(
				"the copy is not the same:\n%#v\n%#v", original.Interface(), copied.Interface()))
			must.Eq(t, known[name], sharedParts(name, original, copied))
		})
	}
}
