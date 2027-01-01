// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package admission

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/common/types/traits"
	"google.golang.org/protobuf/types/known/structpb"
)

// Migrations of custom objects (operator framework phase 4): when the schema
// version of a kind is raised, the CEL expressions of its migration convert
// the stored objects. They see:
//
//   - self: the stored object, as the rules see it ({"kind", "metadata",
//     "spec", "status"}),
//   - fromVersion: the schema version the object is stored at,
//   - toVersion: the new schema version of the kind,
//
// and return the new spec (or status) as a map. Maps have two helpers for
// this: m.merge(other) returns m with the entries of other added or
// replaced, m.omit(["a", "b"]) returns m without the keys a and b. For
// example, renaming the field "port" to a list "ports":
//
//	self.spec.omit(["port"]).merge({"ports": [self.spec.port]})
const (
	VarFromVersion = "fromVersion"
	VarToVersion   = "toVersion"
)

// MigrationEngine compiles and evaluates migration expressions. Compiled
// programs are cached per kind, as long as its migration and version are the
// same. It is safe for concurrent use.
type MigrationEngine struct {
	env *celEnv

	lock  sync.Mutex
	cache map[string]*compiledMigration
}

type compiledMigration struct {
	migration structs.ObjectKindMigration
	toVersion uint64
	prepared  *PreparedMigration
	err       error
}

// NewMigrationEngine returns a new migration engine.
func NewMigrationEngine() (*MigrationEngine, error) {
	env, err := newCELEnv(
		cel.Variable(VarSelf, cel.DynType),
		cel.Variable(VarFromVersion, cel.IntType),
		cel.Variable(VarToVersion, cel.IntType),
		quantityFunction(),
		mapHelperFunctions(),
	)
	if err != nil {
		return nil, err
	}
	return &MigrationEngine{env: env, cache: make(map[string]*compiledMigration)}, nil
}

var dynMapType = cel.MapType(cel.DynType, cel.DynType)

// mapHelperFunctions declares m.merge(other) and m.omit(keys).
func mapHelperFunctions() cel.EnvOption {
	return cel.Lib(mapHelpersLib{})
}

type mapHelpersLib struct{}

func (mapHelpersLib) LibraryName() string { return "norca.migration.maps" }

func (mapHelpersLib) ProgramOptions() []cel.ProgramOption { return nil }

func (mapHelpersLib) CompileOptions() []cel.EnvOption {
	return []cel.EnvOption{
		cel.Function("merge",
			cel.MemberOverload("map_merge_map", []*cel.Type{dynMapType, dynMapType}, dynMapType,
				cel.BinaryBinding(func(a, b ref.Val) ref.Val {
					am, ok1 := a.(traits.Mapper)
					bm, ok2 := b.(traits.Mapper)
					if !ok1 || !ok2 {
						return types.NewErr("merge() requires two maps")
					}
					out := map[ref.Val]ref.Val{}
					copyEntries(out, am, nil)
					copyEntries(out, bm, nil)
					return types.NewRefValMap(types.DefaultTypeAdapter, out)
				}))),
		cel.Function("omit",
			cel.MemberOverload("map_omit_list", []*cel.Type{dynMapType, cel.ListType(cel.DynType)}, dynMapType,
				cel.BinaryBinding(func(a, b ref.Val) ref.Val {
					am, ok1 := a.(traits.Mapper)
					keys, ok2 := b.(traits.Lister)
					if !ok1 || !ok2 {
						return types.NewErr("omit() requires a map and a list")
					}
					out := map[ref.Val]ref.Val{}
					copyEntries(out, am, keys)
					return types.NewRefValMap(types.DefaultTypeAdapter, out)
				}))),
	}
}

// copyEntries copies the entries of m to out, except the keys in skip.
func copyEntries(out map[ref.Val]ref.Val, m traits.Mapper, skip traits.Lister) {
	omit := map[ref.Val]struct{}{}
	if skip != nil {
		for it := skip.Iterator(); it.HasNext() == types.True; {
			for _, k := range sameKeys(it.Next()) {
				omit[k] = struct{}{}
			}
		}
	}
	for it := m.Iterator(); it.HasNext() == types.True; {
		k := it.Next()
		if _, ok := omit[k]; ok {
			continue
		}
		// Replace an equal key of another number type.
		for _, same := range sameKeys(k) {
			delete(out, same)
		}
		out[k] = m.Get(k)
	}
}

// sameKeys returns the values that are the same key as k: k itself, and a number
// also in the other number types. It is empty when k can't be a key.
func sameKeys(k ref.Val) []ref.Val {
	switch k.(type) {
	case types.String, types.Bool:
		return []ref.Val{k}
	case types.Int, types.Uint, types.Double:
	default:
		return nil
	}
	var keys []ref.Val
	for _, t := range []ref.Type{types.IntType, types.UintType, types.DoubleType} {
		if n := k.ConvertToType(t); n.Equal(k) == types.True {
			keys = append(keys, n)
		}
	}
	return keys
}

// compileExpr compiles a migration expression, which must return a map.
func (e *MigrationEngine) compileExpr(expr string) (cel.Program, error) {
	ast, iss := e.env.Compile(expr)
	if iss != nil && iss.Err() != nil {
		return nil, iss.Err()
	}
	out := ast.OutputType()
	if !dynMapType.IsAssignableType(out) && !out.IsExactType(cel.DynType) {
		return nil, fmt.Errorf("expression must evaluate to a map, not %s", out)
	}
	return e.env.program(ast)
}

// PreparedMigration is the compiled migration of a kind.
type PreparedMigration struct {
	spec      cel.Program
	status    cel.Program
	toVersion uint64
}

// Compile compiles the migration of the kind and returns an error that
// names every expression that does not compile.
func (e *MigrationEngine) Compile(m *structs.ObjectKindMigration) error {
	_, err := e.Prepare(m, 1)
	return err
}

// Prepare compiles a migration to the schema version toVersion. A nil
// migration gives a migration that changes nothing.
func (e *MigrationEngine) Prepare(m *structs.ObjectKindMigration, toVersion uint64) (*PreparedMigration, error) {
	p := &PreparedMigration{toVersion: toVersion}
	if m == nil {
		return p, nil
	}
	var errs []error
	var err error
	if m.Spec != "" {
		if p.spec, err = e.compileExpr(m.Spec); err != nil {
			errs = append(errs, fmt.Errorf("spec: %v", err))
		}
	}
	if m.Status != "" {
		if p.status, err = e.compileExpr(m.Status); err != nil {
			errs = append(errs, fmt.Errorf("status: %v", err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return p, nil
}

// ForKind returns the compiled migration of a stored kind, which is cached. The
// modify index of the kind does not say whether it is still the right one: a
// restored state can have another migration at the same one.
func (e *MigrationEngine) ForKind(kind *structs.ObjectKind) (*PreparedMigration, error) {
	key := kind.KindRef()
	var migration structs.ObjectKindMigration // without one it is the same as an empty one
	if kind.Migration != nil {
		migration = *kind.Migration
	}
	e.lock.Lock()
	cached, ok := e.cache[key]
	e.lock.Unlock()
	if ok && cached.migration == migration && cached.toVersion == kind.SchemaVersion() {
		return cached.prepared, cached.err
	}
	p, err := e.Prepare(kind.Migration, kind.SchemaVersion())
	if kind.ModifyIndex != 0 {
		e.lock.Lock()
		e.cache[key] = &compiledMigration{migration: migration, toVersion: kind.SchemaVersion(), prepared: p, err: err}
		e.lock.Unlock()
	}
	return p, err
}

// Forget removes the cached programs of a kind.
func (e *MigrationEngine) Forget(kindRef string) {
	e.lock.Lock()
	defer e.lock.Unlock()
	delete(e.cache, kindRef)
}

// Migrate runs the migration on an object. self is the object as the rules
// see it (see ObjectValue). It returns the new spec and status; a part
// without an expression is returned unchanged.
func (p *PreparedMigration) Migrate(ctx context.Context, self any, fromVersion uint64,
	spec, status map[string]any) (map[string]any, map[string]any, error) {

	if p.spec == nil && p.status == nil {
		return spec, status, nil
	}
	ctx, cancel := context.WithTimeout(ctx, celEvalTimeout)
	defer cancel()
	vars := map[string]any{
		VarSelf:        self,
		VarFromVersion: int64(fromVersion),
		VarToVersion:   int64(p.toVersion),
	}
	run := func(part string, prg cel.Program, current map[string]any) (map[string]any, error) {
		if prg == nil {
			return current, nil
		}
		out, _, err := prg.ContextEval(ctx, vars)
		if err != nil {
			return nil, fmt.Errorf("%s migration failed: %v", part, err)
		}
		m, err := celMapToGo(out)
		if err != nil {
			return nil, fmt.Errorf("%s migration: %v", part, err)
		}
		return m, nil
	}
	newSpec, err := run("spec", p.spec, spec)
	if err != nil {
		return nil, nil, err
	}
	newStatus, err := run("status", p.status, status)
	if err != nil {
		return nil, nil, err
	}
	return newSpec, newStatus, nil
}

// celMapToGo converts a CEL map to the JSON-like Go form of objects.
func celMapToGo(v ref.Val) (map[string]any, error) {
	if _, ok := v.(traits.Mapper); !ok {
		return nil, fmt.Errorf("result is a %s, not a map", v.Type().TypeName())
	}
	left := structs.MaxCustomObjectSize
	out, err := celToGo(v, &left)
	if err != nil {
		return nil, fmt.Errorf("result can't be converted to JSON: %v", err)
	}
	return out.(map[string]any), nil
}

// celToGo converts a CEL value to the JSON-like Go form of objects. The JSON
// form of CEL has a string for an integer that a float64 can't hold; an object
// keeps the integer.
//
// left is how many bytes the JSON may still have, at least. A value can hold the
// same part many times, so that it is far larger written out than in memory.
func celToGo(v ref.Val, left *int) (any, error) {
	if *left -= 1 + textLen(v); *left < 0 {
		return nil, fmt.Errorf("it is larger than %d bytes", structs.MaxCustomObjectSize)
	}
	switch t := v.(type) {
	case types.Int:
		return structs.ObjectNumber(int64(t)), nil
	case types.Uint:
		return structs.ObjectNumberUnsigned(uint64(t)), nil
	case types.Double:
		if f := float64(t); math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("%v is not a finite number", f)
		}
		return float64(t), nil
	case traits.Mapper:
		out := map[string]any{}
		for it := t.Iterator(); it.HasNext() == types.True; {
			key := it.Next()
			name, ok := key.(types.String)
			if !ok {
				return nil, fmt.Errorf("the key %v of a map is a %s, not a string", key.Value(), key.Type().TypeName())
			}
			e, err := celToGo(t.Get(key), left)
			if err != nil {
				return nil, err
			}
			*left -= len(name)
			out[string(name)] = e
		}
		return out, nil
	case traits.Lister:
		out := []any{}
		for it := t.Iterator(); it.HasNext() == types.True; {
			e, err := celToGo(it.Next(), left)
			if err != nil {
				return nil, err
			}
			out = append(out, e)
		}
		return out, nil
	}

	native, err := v.ConvertToNative(reflect.TypeFor[*structpb.Value]())
	if err != nil {
		return nil, err
	}
	return native.(*structpb.Value).AsInterface(), nil
}
