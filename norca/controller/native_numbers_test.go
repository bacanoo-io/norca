// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package controller_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/controller"
	"github.com/bacanoo-io/norca/norca/controller/fake"
	"github.com/shoenig/test/must"
)

const numbersDoc = `{"half":0.5,"id":9007199254740993,"large":18446744073709551615,"size":2}`

// The integers of a native object keep their digits, as in the Variables
// storage, and a whole number can be read into an integer field.
func testNativeNumbers(t *testing.T, backend controller.Backend) {
	ctx := context.Background()
	objects, err := controller.NewNativeObjects(widgetKind, backend)
	must.NoError(t, err)

	out, err := objects.Create(ctx, &controller.Object{
		Key: controller.ObjectKey{Namespace: "default", Name: "n"}, Spec: json.RawMessage(numbersDoc)})
	must.NoError(t, err)
	must.Eq(t, numbersDoc, string(out.Spec))

	_, err = objects.UpdateStatus(ctx, out, json.RawMessage(numbersDoc))
	must.NoError(t, err)
	out, err = objects.Get(ctx, out.Key)
	must.NoError(t, err)
	must.Eq(t, numbersDoc, string(out.Spec))
	must.Eq(t, numbersDoc, string(out.Status))

	var spec struct {
		ID    int64
		Large uint64
		Size  int
	}
	must.NoError(t, out.DecodeSpec(&spec))
	must.Eq(t, 9007199254740993, spec.ID)
	must.Eq(t, 18446744073709551615, spec.Large)
	must.Eq(t, 2, spec.Size)
}

func TestNativeObjects_Numbers(t *testing.T) {
	testNativeNumbers(t, fake.New())
}

func TestIntegration_NativeObjects_Numbers(t *testing.T) {
	client := startAgent(t, 8)
	registerWidgetKind(t, client)
	testNativeNumbers(t, controller.NewBackend(client))
}

func TestObject_ToCustomObject_Numbers(t *testing.T) {
	o := &controller.Object{Kind: widgetKind, Key: controller.ObjectKey{Namespace: "default", Name: "n"}, Spec: json.RawMessage(numbersDoc)}
	co, err := o.ToCustomObject()
	must.NoError(t, err)
	must.Eq(t, map[string]any{"half": json.Number("0.5"), "id": json.Number("9007199254740993"),
		"large": json.Number("18446744073709551615"), "size": json.Number("2")}, co.Spec)

	for _, bad := range []string{`{"a":1} {}`, `[1]`, `5`} {
		o.Spec = json.RawMessage(bad)
		_, err := o.ToCustomObject()
		must.ErrorContains(t, err, "invalid spec", must.Sprint(bad))
	}

	// A number that the caller sets is taken as it is.
	back, err := controller.ObjectFromCustomObject(widgetKind, &api.CustomObject{Group: widgetKind.Group, Kind: widgetKind.Kind, Name: "n",
		Spec: map[string]any{"id": uint64(1 << 63)}})
	must.NoError(t, err)
	must.Eq(t, `{"id":9223372036854775808}`, string(back.Spec))
}
