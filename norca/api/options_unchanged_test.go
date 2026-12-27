// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"context"
	"io"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// A program may keep one QueryOptions or WriteOptions for several calls, also
// at the same time: no method of the module writes into the options it gets.
// The test calls every method that takes options, so it covers new ones too.
func TestClient_KeepsCallerOptions(t *testing.T) {
	testutil.Parallel(t)

	// A list cannot be decoded from this: only the requests matter here.
	c, _ := recordingServer(t, `{}`)

	called := 0
	client := reflect.ValueOf(c)
	for i := range client.NumMethod() {
		// Nodes(), Jobs() and the others that return a handle.
		handle := client.Method(i)
		if handle.Type().NumIn() != 0 || handle.Type().NumOut() != 1 ||
			handle.Type().Out(0).Kind() != reflect.Pointer {
			continue
		}
		called += callWithOptions(t, client.Type().Method(i).Name, handle.Call(nil)[0])
	}
	called += callWithOptions(t, "Nodes().Meta", reflect.ValueOf(c.Nodes().Meta()))
	must.Greater(t, 200, called)
}

// callWithOptions calls each method of handle that takes options and returns how
// many there were.
func callWithOptions(t *testing.T, name string, handle reflect.Value) int {
	called := 0
	for i := range handle.NumMethod() {
		method := handle.Method(i)
		var args, options, before []reflect.Value
		for j := range method.Type().NumIn() {
			arg, isOptions := callArg(method.Type().In(j))
			args = append(args, arg)
			if isOptions {
				unchanged, _ := callArg(method.Type().In(j))
				options, before = append(options, arg), append(before, unchanged)
			}
		}
		if len(options) == 0 {
			continue
		}
		called++
		t.Run(name+"."+handle.Type().Method(i).Name, func(t *testing.T) {
			if method.Type().IsVariadic() {
				method.CallSlice(args)
			} else {
				method.Call(args)
			}
			for j := range options {
				got, want := options[j].Interface(), before[j].Interface()
				must.True(t, reflect.DeepEqual(want, got), must.Sprintf("got %+v, want %+v", got, want))
			}
		})
	}
	return called
}

// callArg returns an argument of the type for a call, and whether it holds
// options that have to stay as they are.
func callArg(typ reflect.Type) (reflect.Value, bool) {
	kept := map[string]string{"keep": "1"}
	switch typ {
	case reflect.TypeFor[*QueryOptions]():
		return reflect.ValueOf(&QueryOptions{Prefix: "kept", Params: kept, Headers: kept}), true
	case reflect.TypeFor[*WriteOptions]():
		return reflect.ValueOf(&WriteOptions{Headers: kept}), true
	case reflect.TypeFor[*CSISnapshotListRequest]():
		return reflect.ValueOf(&CSISnapshotListRequest{
			Secrets:      CSISecrets{"k": "v"},
			QueryOptions: QueryOptions{Headers: kept},
		}), true
	case reflect.TypeFor[context.Context]():
		return reflect.ValueOf(context.Background()), false
	case reflect.TypeFor[io.Reader]():
		return reflect.ValueOf(strings.NewReader("")), false
	case reflect.TypeFor[io.Writer]():
		return reflect.ValueOf(io.Discard), false
	}
	switch typ.Kind() {
	case reflect.Pointer:
		return reflect.New(typ.Elem()), false
	case reflect.String:
		return reflect.ValueOf("x").Convert(typ), false
	default:
		return reflect.Zero(typ), false
	}
}

// What a method adds is in its request, beside the options of the caller, and
// not in the next one.
func TestClient_AddsToOptions(t *testing.T) {
	testutil.Parallel(t)

	c, requests := recordingServer(t, `[]`)
	q := &QueryOptions{Params: map[string]string{"keep": "1"}}
	alloc := &Allocation{ID: "a"}
	for want, call := range map[string]func(q *QueryOptions){
		"/v1/client/fs/ls/a?path=p":       func(q *QueryOptions) { _, _, _ = c.AllocFS().List(alloc, "p", q) },
		"/v1/client/fs/stat/a?path=p":     func(q *QueryOptions) { _, _, _ = c.AllocFS().Stat(alloc, "p", q) },
		"/v1/client/metadata?node_id=n":   func(q *QueryOptions) { _, _ = c.Nodes().Meta().Read("n", q) },
		"/v1/agent/host?node_id=n":        func(q *QueryOptions) { _, _ = c.Agent().Host("", "n", q) },
		"/v1/vars?prefix=p":               func(q *QueryOptions) { _, _, _ = c.Variables().PrefixList("p", q) },
		"/v1/namespaces?prefix=p":         func(q *QueryOptions) { _, _, _ = c.Namespaces().PrefixList("p", q) },
		"/v1/node/pools?prefix=p":         func(q *QueryOptions) { _, _, _ = c.NodePools().PrefixList("p", q) },
		"/v1/nodes?prefix=p":              func(q *QueryOptions) { _, _, _ = c.Nodes().PrefixListOpts("p", q) },
		"/v1/quotas?prefix=p":             func(q *QueryOptions) { _, _, _ = c.Quotas().PrefixList("p", q) },
		"/v1/quota-usages?prefix=p":       func(q *QueryOptions) { _, _, _ = c.Quotas().PrefixListUsage("p", q) },
		"/v1/admission-policies?prefix=p": func(q *QueryOptions) { _, _, _ = c.AdmissionPolicies().PrefixList("p", q) },
		"/v1/agent/pprof/goroutine?debug=2&gc=0&node_id=n&seconds=0&server_id=": func(q *QueryOptions) {
			_, _ = c.Agent().Lookup("goroutine", PprofOptions{NodeID: "n", Debug: 2}, q)
		},
	} {
		call(nil)
		must.Eq(t, []string{"GET " + want}, requests())
		call(q)
		path, query, _ := strings.Cut(want, "?")
		withKeep, err := url.ParseQuery(query + "&keep=1")
		must.NoError(t, err)
		must.Eq(t, []string{"GET " + path + "?" + withKeep.Encode()}, requests())
	}
}
