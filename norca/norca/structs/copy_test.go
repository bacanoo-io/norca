// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// copiedTypes are where the search for the types with a Copy method begins. Those that their
// fields lead to are found.
var copiedTypes = []any{
	&Job{}, &Allocation{}, &Node{}, &Evaluation{}, &Deployment{}, &JobSummary{}, &JobSubmission{},
	&Namespace{}, &NodePool{}, &ACLToken{}, &NodeEvent{}, &ComparableResources{}, &SchedulerConfiguration{},
	&ACLRole{}, &ACLAuthMethod{}, &ACLBindingRule{}, &RootKeyMeta{}, &VariableEncrypted{}, &VariableDecrypted{},
	&CSIVolume{}, &CSIPlugin{}, &CSIInfo{}, &CSIVolumeNodeUsage{}, &TaskCSIPluginConfig{},
	&ClientHostVolumeConfig{}, &ServiceRegistration{}, &ServiceIntention{},
}

// sharedOnPurpose are the ends of the paths of the parts that a copy shares with the original, as
// nothing ever writes to them: a longer list or another object takes their place.
var sharedOnPurpose = []string{
	".AllocStates",
	".ClientStop",
	// never stored: they are made for each answer
	"CSIPlugin.Allocations[]",
}

// withCopy returns the types with a Copy method among t and what its fields lead to.
func withCopy(t reflect.Type, found map[reflect.Type]bool, seen map[reflect.Type]bool) {
	if seen[t] {
		return
	}
	seen[t] = true
	if m, ok := reflect.PointerTo(t).MethodByName("Copy"); ok && t.Kind() == reflect.Struct &&
		m.Type.NumIn() == 1 && m.Type.NumOut() == 1 {
		found[t] = true
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice:
		withCopy(t.Elem(), found, seen)
	case reflect.Map:
		withCopy(t.Elem(), found, seen)
	case reflect.Struct:
		for i := range t.NumField() {
			if t.Field(i).IsExported() {
				withCopy(t.Field(i).Type, found, seen)
			}
		}
	}
}

// fill sets all exported fields to a value that is not zero, and gives each list and map an entry.
func fill(v reflect.Value, n *int) {
	*n++
	if v.Type() == reflect.TypeFor[time.Time]() {
		v.Set(reflect.ValueOf(time.Unix(int64(*n), 0).UTC()))
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem(), n)
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fill(v.Field(i), n)
			}
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0), n)
	case reflect.Map:
		key, elem := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fill(key, n)
		fill(elem, n)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(key, elem)
	case reflect.String:
		v.SetString(fmt.Sprintf("s%d", *n))
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(int64(1 + *n%100))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(uint64(1 + *n%100))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(float64(1 + *n%100))
	case reflect.Interface:
		v.Set(reflect.ValueOf(map[string]any{"list": []any{"x"}}))
	}
}

// sharedParts calls found with the path of each map, list and pointer that a and b have in common.
func sharedParts(path string, a, b reflect.Value, found func(path string)) {
	if a.Type() == reflect.TypeFor[time.Time]() {
		return
	}
	switch a.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice:
		if a.IsNil() || b.IsNil() {
			return
		}
		// all values without a size can have one address
		empty := a.Kind() == reflect.Slice && a.Len() == 0 || a.Kind() == reflect.Pointer && a.Type().Elem().Size() == 0
		if a.Pointer() == b.Pointer() && !empty {
			found(path)
			return
		}
	}
	switch a.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !a.IsNil() && !b.IsNil() {
			sharedParts(path, a.Elem(), b.Elem(), found)
		}
	case reflect.Struct:
		for i := range a.NumField() {
			if a.Type().Field(i).IsExported() {
				sharedParts(path+"."+a.Type().Field(i).Name, a.Field(i), b.Field(i), found)
			}
		}
	case reflect.Slice:
		for i := range min(a.Len(), b.Len()) {
			sharedParts(path+"[]", a.Index(i), b.Index(i), found)
		}
	case reflect.Map:
		for _, k := range a.MapKeys() {
			if other := b.MapIndex(k); other.IsValid() {
				sharedParts(path+"{}", a.MapIndex(k), other, found)
			}
		}
	}
}

func TestCopy_SharesNothing(t *testing.T) {
	ci.Parallel(t)

	types := make(map[reflect.Type]bool)
	seen := make(map[reflect.Type]bool)
	for _, x := range copiedTypes {
		withCopy(reflect.TypeOf(x).Elem(), types, seen)
	}
	for _, typ := range slices.SortedFunc(maps.Keys(types), func(a, b reflect.Type) int {
		return strings.Compare(a.String(), b.String())
	}) {
		t.Run(typ.String(), func(t *testing.T) {
			original, n := reflect.New(typ), 0
			fill(original.Elem(), &n)

			copied := original.MethodByName("Copy").Call(nil)[0]
			if copied.Kind() == reflect.Pointer {
				copied = copied.Elem()
			}
			must.Eq(t, original.Elem().Interface(), copied.Interface(), must.Sprint("the copy is not the same"))
			sharedParts(typ.Name(), original.Elem(), copied, func(path string) {
				if !slices.ContainsFunc(sharedOnPurpose, func(end string) bool { return strings.HasSuffix(path, end) }) {
					t.Errorf("the copy shares %s with the original", path)
				}
			})

			// A method of the value has no nil to be called with, and a copy that is no pointer
			// can't tell that there was nothing.
			copyMethod, _ := original.Type().MethodByName("Copy")
			if _, ofValue := typ.MethodByName("Copy"); !ofValue && copyMethod.Type.Out(0).Kind() == reflect.Pointer {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("the copy of nil: %v", r)
					}
				}()
				ofNil := reflect.Zero(original.Type()).MethodByName("Copy").Call(nil)[0]
				must.True(t, ofNil.IsNil(), must.Sprint("the copy of nil is not nil"))
			}
		})
	}
}
