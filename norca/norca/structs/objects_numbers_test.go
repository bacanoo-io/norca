// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"bytes"
	"encoding/json"
	"math"
	"testing"

	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"
)

// The integers of a spec keep all their digits from the request to the state,
// between the servers and in the answer. All other numbers are float64, as
// encoding/json gives them.
func TestDecodeObjectMap_Numbers(t *testing.T) {
	const doc = `{"a":1,"b":1.0,"c":1.5,"d":9007199254740992,"e":9007199254740993,"f":-9007199254740993,` +
		`"g":9223372036854775807,"h":18446744073709551615,"i":18446744073709551616,"j":1e30,"k":[{"l":9007199254740993}],"m":null}`
	expected := map[string]any{
		"a": float64(1), "b": float64(1), "c": 1.5, "d": float64(1 << 53), "e": int64(1<<53 + 1), "f": int64(-1<<53 - 1),
		"g": int64(math.MaxInt64), "h": uint64(math.MaxUint64), "i": float64(1 << 64), "j": 1e30,
		"k": []any{map[string]any{"l": int64(1<<53 + 1)}}, "m": nil,
	}

	m, err := DecodeObjectMap([]byte(doc))
	must.NoError(t, err)
	must.Eq(t, expected, m)

	normalized, err := NormalizeObjectMap(map[string]any{"n": uint64(1<<53 + 1), "small": 5, "s": json.Number("1.0")})
	must.NoError(t, err)
	must.Eq(t, map[string]any{"n": int64(1<<53 + 1), "small": float64(5), "s": float64(1)}, normalized)
	again, err := NormalizeObjectMap(m)
	must.NoError(t, err)
	must.Eq(t, expected, again)

	var obj CustomObject
	must.NoError(t, json.Unmarshal([]byte(`{"Name":"n","Generation":3,"Spec":`+doc+`,"Status":`+doc+`}`), &obj))
	must.Eq(t, &CustomObject{Name: "n", Generation: 3, Spec: expected, Status: expected}, &obj)

	// Between the servers, in the log and in a snapshot.
	var buf bytes.Buffer
	must.NoError(t, codec.NewEncoder(&buf, MsgpackHandle).Encode(&obj))
	var decoded CustomObject
	must.NoError(t, codec.NewDecoder(&buf, MsgpackHandle).Decode(&decoded))
	must.Eq(t, &obj, &decoded)

	// The answer of the HTTP API.
	buf.Reset()
	must.NoError(t, codec.NewEncoder(&buf, JsonHandleWithExtensions).Encode(&obj))
	var answer CustomObject
	must.NoError(t, json.Unmarshal(buf.Bytes(), &answer))
	must.Eq(t, &obj, &answer)

	for _, bad := range []string{`{"a":1e999}`, `{"a":1} {}`, `[1]`, `{"a":1`} {
		_, err := DecodeObjectMap([]byte(bad))
		must.Error(t, err, must.Sprint(bad))
	}
	null, err := DecodeObjectMap([]byte(`null`))
	must.NoError(t, err)
	must.Nil(t, null)
}

func TestCustomObject_ObservedGeneration(t *testing.T) {
	for _, tc := range []struct {
		value any
		want  uint64
	}{
		{float64(3), 3},
		{int64(1<<53 + 1), 1<<53 + 1},
		{uint64(math.MaxUint64), math.MaxUint64},
		{3, 3},
		{2.5, 0},
		{1e30, 0},
		{float64(math.MaxInt64), 0}, // as a float64 it is 2^63
		{float64(-1), 0},
		{int64(-1), 0},
		{-1, 0},
		{"3", 0},
		{nil, 0},
	} {
		obj := &CustomObject{Status: map[string]any{ObjectStatusObservedGeneration: tc.value}}
		must.Eq(t, tc.want, obj.ObservedGeneration(), must.Sprintf("%T %v", tc.value, tc.value))
	}
	must.Eq(t, 0, (&CustomObject{}).ObservedGeneration())
}

func TestObjectCount(t *testing.T) {
	for _, tc := range []struct {
		value any
		count int64
		ok    bool
	}{
		{float64(3), 3, true},
		{int64(1<<53 + 1), 1<<53 + 1, true},
		{uint64(math.MaxInt64), math.MaxInt64, true},
		{uint64(math.MaxInt64 + 1), 0, false},
		{float64(math.MaxInt64), 0, false}, // as a float64 it is 2^63
		{float64(-1), 0, false},
		{int64(-1), 0, false},
		{1.5, 0, false},
		{"3", 0, false},
	} {
		n, ok := ObjectCount(tc.value)
		must.Eq(t, tc.ok, ok, must.Sprintf("%T %v", tc.value, tc.value))
		if ok {
			must.Eq(t, tc.count, n)
		}
	}
}
