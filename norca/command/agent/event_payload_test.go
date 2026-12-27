// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"
)

// The typed methods of an event of the API client return for each payload of
// the servers what a read of the same object returns.
func TestAPIClient_EventPayloads(t *testing.T) {
	ci.Parallel(t)

	tested := map[string]bool{}
	for _, tc := range []struct {
		payload any
		// key is the field of the payload that the method returns, empty for
		// the whole of it.
		key, method string
	}{
		{structs.JobEvent{}, "Job", "Job"},
		{structs.EvaluationEvent{}, "Evaluation", "Evaluation"},
		{structs.AllocationEvent{}, "Allocation", "Allocation"},
		{structs.DeploymentEvent{}, "Deployment", "Deployment"},
		{structs.NodeStreamEvent{}, "Node", "Node"},
		{structs.NodePoolEvent{}, "NodePool", "NodePool"},
		{structs.ServiceRegistrationStreamEvent{}, "Service", "Service"},
		{structs.VariableEvent{}, "Variable", "Variable"},
		{structs.QuotaSpecEvent{}, "QuotaSpec", "QuotaSpec"},
		{structs.QuotaUsageEvent{}, "QuotaUsage", "QuotaUsage"},
		{structs.SchedulerConfigEvent{}, "SchedulerConfig", "SchedulerConfig"},
		{structs.AutopilotConfigEvent{}, "AutopilotConfig", "AutopilotConfig"},
		{structs.NamespaceEvent{}, "Namespace", "NamespaceObject"},
		{structs.CSIVolumeEvent{}, "Volume", "CSIVolume"},
		{structs.ConsulKVEvent{}, "ConsulKV", "ConsulKVChange"},
		{structs.CustomObjectEvent{}, "Object", "CustomObject"},
		{structs.ObjectKindEvent{}, "ObjectKind", "ObjectKind"},
		{structs.CustomObjectEventsEvent{}, "", "CustomObjectEvents"},
		{structs.RiggerStackEvent{}, "Record", "RiggerStackRecord"},
		{structs.ScalingDecisionEvent{}, "", "ScalingDecision"},
	} {
		tested[tc.method] = true
		t.Run(tc.method, func(t *testing.T) {
			payload := reflect.New(reflect.TypeOf(tc.payload))
			fillValue(payload.Elem(), map[reflect.Type]bool{})
			var raw bytes.Buffer
			must.NoError(t, codec.NewEncoder(&raw, structs.JsonHandleWithExtensions).Encode(payload.Interface()))

			var ev api.Event
			must.NoError(t, json.Unmarshal([]byte(`{"Payload":`+raw.String()+`}`), &ev))
			res := reflect.ValueOf(&ev).MethodByName(tc.method).Call(nil)
			err, _ := res[len(res)-1].Interface().(error)
			must.NoError(t, err)

			object := json.RawMessage(raw.Bytes())
			if tc.key != "" {
				var fields map[string]json.RawMessage
				must.NoError(t, json.Unmarshal(raw.Bytes(), &fields))
				object = fields[tc.key]
			}
			want := reflect.New(res[0].Type().Elem())
			must.NoError(t, json.Unmarshal(object, want.Interface()))
			must.False(t, want.Elem().IsZero())
			must.True(t, reflect.DeepEqual(want.Interface(), res[0].Interface()),
				must.Sprintf("read: %+v\nevent: %+v", want.Interface(), res[0].Interface()))
		})
	}

	// A new typed method belongs into the table.
	typ := reflect.TypeFor[*api.Event]()
	for i := range typ.NumMethod() {
		m := typ.Method(i)
		if n := m.Type.NumOut(); n >= 2 && m.Type.NumIn() == 1 && m.Type.Out(0).Kind() == reflect.Pointer {
			must.True(t, tested[m.Name], must.Sprint(m.Name, " has no test"))
		}
	}
}

// The durations of an autopilot configuration come as numbers in an event and as
// texts from the endpoint of the operators.
func TestAPIClient_EventAutopilotConfig(t *testing.T) {
	ci.Parallel(t)

	var raw bytes.Buffer
	must.NoError(t, codec.NewEncoder(&raw, structs.JsonHandleWithExtensions).Encode(&structs.AutopilotConfigEvent{
		AutopilotConfig: &structs.AutopilotConfig{ServerStabilizationTime: 10 * time.Second, MinQuorum: 3}}))
	var ev api.Event
	must.NoError(t, json.Unmarshal([]byte(`{"Payload":`+raw.String()+`}`), &ev))
	conf, err := ev.AutopilotConfig()
	must.NoError(t, err)
	must.Eq(t, &api.AutopilotConfiguration{ServerStabilizationTime: 10 * time.Second, MinQuorum: 3}, conf)
}

// fillValue sets everything below v to a value that is not zero; a type inside
// itself stays empty.
func fillValue(v reflect.Value, open map[reflect.Type]bool) {
	switch v.Type() {
	case reflect.TypeFor[json.RawMessage]():
		v.SetBytes([]byte(`{"a":1}`))
		return
	case reflect.TypeFor[time.Time]():
		v.Set(reflect.ValueOf(time.Unix(1700000000, 123456789).UTC()))
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		if !open[v.Type().Elem()] {
			v.Set(reflect.New(v.Type().Elem()))
			fillValue(v.Elem(), open)
		}
	case reflect.Struct:
		if open[v.Type()] {
			return
		}
		open[v.Type()] = true
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fillValue(v.Field(i), open)
			}
		}
		delete(open, v.Type())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillValue(v.Index(0), open)
	case reflect.Map:
		key, elem := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fillValue(key, open)
		fillValue(elem, open)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(key, elem)
	case reflect.Interface:
		if v.NumMethod() == 0 {
			v.Set(reflect.ValueOf("any"))
		}
	case reflect.String:
		v.SetString("text")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32:
		v.SetInt(3)
	case reflect.Int64:
		v.SetInt(1767225600123456789) // more than a float64 holds
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(3)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1.5)
	}
}
