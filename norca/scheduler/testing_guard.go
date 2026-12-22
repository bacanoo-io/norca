// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"hash/maphash"
	"math"
	"reflect"
	"time"

	memdb "github.com/hashicorp/go-memdb"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// StateGuard remembers what the objects of a state look like, and tells later
// which of them were written to. The objects of the state are shared by every
// reader of the server, so a scheduler must copy what it changes. Only tests use
// it.
//
// It also sees a write behind the end of a slice, into its spare capacity. No
// reader sees that value, but two schedulers that append to the same stored
// slice write to the same memory.
type StateGuard struct {
	objects []guardedObject
	seed    maphash.Seed
}

type guardedObject struct {
	name   string
	value  reflect.Value
	fields []uint64
}

// NewStateGuard remembers the objects of the state.
func NewStateGuard(s *state.StateStore) (*StateGuard, error) {
	g := &StateGuard{seed: maphash.MakeSeed()}
	h := g.hasher()
	each := func(name func(any) string) func(memdb.ResultIterator, error) error {
		return func(iter memdb.ResultIterator, err error) error {
			if err != nil {
				return err
			}
			for raw := iter.Next(); raw != nil; raw = iter.Next() {
				v := reflect.ValueOf(raw).Elem()
				g.objects = append(g.objects, guardedObject{name(raw), v, h.fields(v)})
			}
			return nil
		}
	}
	for _, err := range []error{
		each(func(o any) string { return "node " + o.(*structs.Node).ID })(s.Nodes(nil)),
		each(func(o any) string { return "node pool " + o.(*structs.NodePool).Name })(s.NodePools(nil, state.SortDefault)),
		each(func(o any) string { return "job " + o.(*structs.Job).ID })(s.Jobs(nil)),
		each(func(o any) string {
			return fmt.Sprintf("job %s version %d", o.(*structs.Job).ID, o.(*structs.Job).Version)
		})(s.JobVersions(nil)),
		each(func(o any) string { return "allocation " + o.(*structs.Allocation).ID })(s.Allocs(nil, state.SortDefault)),
		each(func(o any) string { return "evaluation " + o.(*structs.Evaluation).ID })(s.Evals(nil, state.SortDefault)),
		each(func(o any) string { return "deployment " + o.(*structs.Deployment).ID })(s.Deployments(nil, state.SortDefault)),
		each(func(o any) string { return "namespace " + o.(*structs.Namespace).Name })(s.Namespaces(nil)),
		each(func(o any) string { return "quota " + o.(*structs.QuotaSpec).Name })(s.QuotaSpecs(nil, state.SortDefault)),
		each(func(o any) string { return "quota usage " + o.(*structs.QuotaUsage).Name })(s.QuotaUsages(nil, state.SortDefault)),
		each(func(o any) string { return "volume " + o.(*structs.CSIVolume).ID })(s.CSIVolumes(nil)),
		each(func(o any) string { return "plugin " + o.(*structs.CSIPlugin).ID })(s.CSIPlugins(nil)),
	} {
		if err != nil {
			return nil, err
		}
	}
	return g, nil
}

// Changed returns the objects that were written to since, with the names of the
// fields.
func (g *StateGuard) Changed() []string {
	var out []string
	h := g.hasher()
	for _, o := range g.objects {
		for i, sum := range h.fields(o.value) {
			if sum != o.fields[i] {
				out = append(out, fmt.Sprintf("%s: field %s", o.name, o.value.Type().Field(i).Name))
			}
		}
	}
	return out
}

func (g *StateGuard) hasher() *stateHasher {
	return &stateHasher{seed: g.seed, seen: map[seenPointer]uint64{}}
}

// stateHasher computes a sum of everything a value points to. It visits what
// several objects share, as the job of the allocations, only once.
type stateHasher struct {
	seed maphash.Seed
	seen map[seenPointer]uint64
}

type seenPointer struct {
	at  uintptr
	typ reflect.Type
}

func (h *stateHasher) fields(v reflect.Value) []uint64 {
	out := make([]uint64, v.NumField())
	for i := range out {
		out[i] = h.sum(v.Field(i))
	}
	return out
}

func mix(a, b uint64) uint64 {
	a ^= b + 0x9e3779b97f4a7c15 + a<<6 + a>>2
	return a * 0xff51afd7ed558ccd
}

func (h *stateHasher) sum(v reflect.Value) uint64 {
	switch v.Kind() {
	case reflect.Bool:
		if v.Bool() {
			return 1
		}
		return 2
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return mix(3, uint64(v.Int()))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return mix(4, v.Uint())
	case reflect.Float32, reflect.Float64:
		return mix(5, math.Float64bits(v.Float()))
	case reflect.String:
		return maphash.String(h.seed, v.String())
	case reflect.Interface:
		if v.IsNil() {
			return 6
		}
		return h.sum(v.Elem())
	case reflect.Pointer:
		if v.IsNil() || v.Type().Elem() == reflect.TypeFor[time.Location]() {
			return 7
		}
		key := seenPointer{v.Pointer(), v.Type()}
		if sum, ok := h.seen[key]; ok {
			return sum
		}
		h.seen[key] = 8 // ends a circle
		sum := mix(8, h.sum(v.Elem()))
		h.seen[key] = sum
		return sum
	case reflect.Slice:
		if v.IsNil() {
			return 9
		}
		sum := mix(10, uint64(v.Len()))
		for _, e := range v.Slice(0, v.Cap()).Seq2() {
			sum = mix(sum, h.sum(e))
		}
		return sum
	case reflect.Array:
		sum := uint64(11)
		for i := range v.Len() {
			sum = mix(sum, h.sum(v.Index(i)))
		}
		return sum
	case reflect.Map:
		if v.IsNil() {
			return 12
		}
		sum := mix(13, uint64(v.Len()))
		for iter := v.MapRange(); iter.Next(); {
			sum += mix(h.sum(iter.Key()), h.sum(iter.Value()))
		}
		return sum
	case reflect.Struct:
		sum := uint64(14)
		for i := range v.NumField() {
			sum = mix(sum, h.sum(v.Field(i)))
		}
		return sum
	default:
		// Functions and channels: the state holds none
		return 15
	}
}
