// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// ConsulKV.List asks GET /v1/consul-kv with the key space, the prefix and
// the backend, and decodes the keys with their values (base64 in JSON).
func TestConsulKV_List(t *testing.T) {
	testutil.Parallel(t)

	var got url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		must.Eq(t, "/v1/consul-kv", r.URL.Path)
		got = r.URL.Query()
		w.Header().Set("X-Nomad-Index", "17")
		_, _ = w.Write([]byte(`{"Namespace":"prod","Path":"apps/kv","Prefix":"web/","Backend":"bus",
			"Entries":[{"Key":"web/a","Value":"AAEC","Flags":0,"ModifyIndex":9}]}`))
	}))
	defer srv.Close()

	conf := DefaultConfig()
	conf.Address = srv.URL
	c, err := NewClient(conf)
	must.NoError(t, err)

	out, meta, err := c.ConsulKV().List(&ConsulKVListOptions{Path: "apps/kv", Prefix: "web/", Backend: ConsulKVBackendBus},
		&QueryOptions{Namespace: "prod"})
	must.NoError(t, err)
	must.Eq(t, "apps/kv", got.Get("path"))
	must.Eq(t, "web/", got.Get("prefix"))
	must.Eq(t, "bus", got.Get("backend"))
	must.Eq(t, "prod", got.Get("namespace"))
	must.Eq(t, uint64(17), meta.LastIndex)
	must.Eq(t, &ConsulKVList{Namespace: "prod", Path: "apps/kv", Prefix: "web/", Backend: "bus",
		Entries: []*ConsulKVListEntry{{Key: "web/a", Value: []byte{0, 1, 2}, ModifyIndex: 9}}}, out)

	// Without options: no parameters.
	_, _, err = c.ConsulKV().List(nil, nil)
	must.NoError(t, err)
	must.Eq(t, "", got.Get("path"))
	must.Eq(t, "", got.Get("backend"))
}

// A key of a release travels with its value as base64 and its reference
// with the path, the backend and the create-only mark.
func TestReleaseKVEntry_JSON(t *testing.T) {
	testutil.Parallel(t)

	data, err := json.Marshal(&ReleaseResource{Type: ReleaseResourceKVEntry, KVEntry: &ReleaseKVEntry{
		Key: "app/config.json", Value: []byte("{}"), CreateOnly: true,
	}})
	must.NoError(t, err)
	must.Eq(t, `{"Type":"kv-entry","KVEntry":{"Key":"app/config.json","Value":"e30=","CreateOnly":true}}`, string(data))

	var ref ReleaseResourceRef
	must.NoError(t, json.Unmarshal([]byte(`{"type":"kv-entry","namespace":"default","name":"consul/kv/app/config.json",
		"kvEntry":{"path":"consul/kv","backend":"auto","createOnly":true}}`), &ref))
	must.Eq(t, &ReleaseKVEntryRef{Path: "consul/kv", Backend: ConsulKVBackendAuto, CreateOnly: true}, ref.KVEntry)
}

func TestEvent_ConsulKVChange(t *testing.T) {
	testutil.Parallel(t)

	ev := decodeTestEvent(t, `{
		"Topic": "ConsulKV", "Type": "KeyDeleted", "Key": "app/x", "Namespace": "default",
		"FilterKeys": ["consul/kv"], "Index": 30,
		"Payload": {"ConsulKV": {"Namespace": "default", "Path": "consul/kv", "Key": "app/x", "Revision": 12}}
	}`)
	must.Eq(t, TopicConsulKV, ev.Topic)
	must.Eq(t, ConsulKVEventKeyDeleted, ev.Type)

	change, err := ev.ConsulKVChange()
	must.NoError(t, err)
	must.Eq(t, &ConsulKVChange{Namespace: "default", Path: "consul/kv", Key: "app/x", Revision: 12}, change)
}
