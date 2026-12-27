// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"testing"

	"github.com/shoenig/test/must"
)

// The numbers of an object that is read keep their digits, and a whole number
// that a server sends as 1.0 can be read into a field of an integer type.
func TestCustomObject_Numbers(t *testing.T) {
	const doc = `{"a":1.0,"b":9007199254740993,"c":1.50,"d":18446744073709551615,"e":1e+30,"f":[{"g":-9007199254740993}],"h":1e18}`
	expected := map[string]any{
		"a": json.Number("1"), "b": json.Number("9007199254740993"), "c": json.Number("1.5"),
		"d": json.Number("18446744073709551615"), "e": json.Number("1e+30"),
		"f": []any{map[string]any{"g": json.Number("-9007199254740993")}}, "h": json.Number("1000000000000000000"),
	}

	var obj CustomObject
	must.NoError(t, json.Unmarshal([]byte(`{"Name":"n","ModifyIndex":7,"Spec":`+doc+`,"Status":`+doc+`}`), &obj))
	must.Eq(t, CustomObject{Name: "n", ModifyIndex: 7, Spec: expected, Status: expected}, obj)

	var events Events
	must.NoError(t, json.Unmarshal([]byte(`{"Index":7,"Events":[
		{"Topic":"CustomObject","Type":"CustomObjectUpserted","Index":7,"Payload":{"Object":{"Name":"n","ModifyIndex":7,"Spec":`+doc+`}}},
		{"Topic":"Node","Key":"k","Payload":{"Node":{"ID":"x","ModifyIndex":7}}},
		{"Topic":"CustomObject","Payload":null}]}`), &events))
	read, err := events.Events[0].CustomObject()
	must.NoError(t, err)
	must.Eq(t, &CustomObject{Name: "n", ModifyIndex: 7, Spec: expected}, read)
	must.Eq(t, uint64(7), events.Events[0].Index)
	must.Eq(t, Topic("Node"), events.Events[1].Topic)
	must.Eq(t, "k", events.Events[1].Key)
	must.Eq(t, map[string]any{"Node": map[string]any{"ID": "x", "ModifyIndex": float64(7)}}, events.Events[1].Payload)
	must.Nil(t, events.Events[2].Payload)

	// Display columns show the number as before.
	for path, text := range map[string]string{"spec.a": "1", "spec.b": "9007199254740993", "spec.c": "1.5",
		"spec.e": "1000000000000000000000000000000", "spec.f[0].g": "-9007199254740993"} {
		v, err := obj.Field(path)
		must.NoError(t, err)
		must.Eq(t, text, FormatObjectValue(v))
	}

	must.Error(t, json.Unmarshal([]byte(`{"Spec":{"a":1e999}}`), &obj))
	_, err = DecodeObjectValue([]byte(`{"a":1} {"b":2}`))
	must.ErrorContains(t, err, "after the JSON value")
}
