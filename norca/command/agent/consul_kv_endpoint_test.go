// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// GET /v1/consul-kv reads the keys of a key space with their values; an
// agent whose servers run no system bus reads them from Variables.
func TestHTTP_ConsulKVList(t *testing.T) {
	ci.Parallel(t)
	httpTest(t, nil, func(s *TestAgent) {
		for key, value := range map[string]string{"app/a.json": "{}", "app/b": "\x00\x01", "other": "x"} {
			var resp structs.VariablesApplyResponse
			must.NoError(t, s.Agent.RPC(structs.VariablesApplyRPCMethod, &structs.VariablesApplyRequest{
				Op: structs.VarOpSet,
				Var: &structs.VariableDecrypted{
					VariableMetadata: structs.VariableMetadata{Namespace: "default", Path: "consul/kv/" + consulkv.EncodeVariablesKey(key, false)},
					Items:            consulkv.EncodeVariableItems([]byte(value), 5),
				},
				WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default"},
			}, &resp))
		}

		req, err := http.NewRequest(http.MethodGet, "/v1/consul-kv?prefix=app/", nil)
		must.NoError(t, err)
		respW := httptest.NewRecorder()
		obj, err := s.Server.ConsulKVListRequest(respW, req)
		must.NoError(t, err)
		must.NotEq(t, "", respW.Header().Get("X-Nomad-Index"))
		out := obj.(*consulKVListBody)
		must.Eq(t, "default", out.Namespace)
		must.Eq(t, "consul/kv", out.Path)
		must.Eq(t, "app/", out.Prefix)
		must.Eq(t, structs.ReleaseKVBackendVariables, out.Backend)
		must.Len(t, 2, out.Entries)
		must.Eq(t, "app/a.json", out.Entries[0].Key)
		must.Eq(t, "{}", string(out.Entries[0].Value))
		must.Eq(t, []byte{0, 1}, out.Entries[1].Value)
		must.Eq(t, uint64(5), out.Entries[1].Flags)
		must.Positive(t, out.Entries[1].ModifyIndex)

		// No key: an empty list.
		req, err = http.NewRequest(http.MethodGet, "/v1/consul-kv?prefix=none/", nil)
		must.NoError(t, err)
		obj, err = s.Server.ConsulKVListRequest(httptest.NewRecorder(), req)
		must.NoError(t, err)
		must.NotNil(t, obj.(*consulKVListBody).Entries)
		must.SliceEmpty(t, obj.(*consulKVListBody).Entries)

		// A backend the servers do not read.
		req, err = http.NewRequest(http.MethodGet, "/v1/consul-kv?backend=nats", nil)
		must.NoError(t, err)
		_, err = s.Server.ConsulKVListRequest(httptest.NewRecorder(), req)
		must.ErrorContains(t, err, "bus, variables or auto")

		req, err = http.NewRequest(http.MethodPut, "/v1/consul-kv", nil)
		must.NoError(t, err)
		_, err = s.Server.ConsulKVListRequest(httptest.NewRecorder(), req)
		must.ErrorContains(t, err, ErrInvalidMethod)
	})
}

// A release request rendered with the API types carries its keys of the
// Consul KV, their values byte for byte.
func TestReleaseRequestFromRendered_KVEntry(t *testing.T) {
	ci.Parallel(t)

	rendered := &api.ReleaseApplyRequest{Resources: []*api.ReleaseResource{
		{Type: api.ReleaseResourceKVEntry, KVEntry: &api.ReleaseKVEntry{
			Namespace: "prod", Path: "apps/kv", Key: "web/config.json", Value: []byte{0xff, 'x'},
			Flags: 3, CreateOnly: true, Backend: api.ConsulKVBackendVariables,
		}},
	}}
	req, err := releaseRequestFromRendered("app", rendered, "default")
	must.NoError(t, err)
	must.Len(t, 1, req.Resources)
	must.Eq(t, &structs.ReleaseKVEntry{
		Namespace: "prod", Path: "apps/kv", Key: "web/config.json", Value: []byte{0xff, 'x'},
		Flags: 3, CreateOnly: true, Backend: structs.ReleaseKVBackendVariables,
	}, req.Resources[0].KVEntry)
}
