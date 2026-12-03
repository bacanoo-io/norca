// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"net/url"
)

// The backends of the built-in Consul KV of Norca, as a key of a release
// and GET /v1/consul-kv name them.
const (
	// ConsulKVBackendAuto is the bucket of the system bus when the servers
	// run a system bus, Variables otherwise (as the clients resolve it).
	ConsulKVBackendAuto = "auto"
	// ConsulKVBackendBus is the bucket of the system bus.
	ConsulKVBackendBus = "bus"
	// ConsulKVBackendVariables keeps a key in the Variable "<path>/<key>".
	ConsulKVBackendVariables = "variables"

	// ConsulKVDefaultPath is the Variables path of the keys when the kv
	// block of the clients names none.
	ConsulKVDefaultPath = "consul/kv"
)

// ReleaseKVEntry is a key of the built-in Consul KV of Norca that a release
// owns (resource type kv-entry). Namespace and Path are the key space: the
// namespace and the Variables path of the kv block of the clients that read
// the key (the release namespace and consul/kv when empty). Value is the
// value, any bytes (base64 in JSON). Flags are kept by the variables
// backend only. A CreateOnly key is created when missing and never written
// again, nor drift. Backend is auto (empty), bus or variables.
type ReleaseKVEntry struct {
	Namespace  string `json:",omitempty"`
	Path       string `json:",omitempty"`
	Key        string
	Value      []byte
	Flags      uint64 `json:",omitempty"`
	CreateOnly bool   `json:",omitempty"`
	Backend    string `json:",omitempty"`
}

// ReleaseKVEntryRef is what the reference of a kv-entry in the status of a
// release records beyond its name "<path>/<key>": the Variables path, the
// backend as the release asks for it and whether the key is created only.
type ReleaseKVEntryRef struct {
	Path       string `json:"path"`
	Backend    string `json:"backend,omitempty"`
	CreateOnly bool   `json:"createOnly,omitempty"`
}

// ConsulKV reads the built-in Consul KV of Norca on the servers.
type ConsulKV struct {
	client *Client
}

// ConsulKV returns a handle on the built-in Consul KV of the servers.
func (c *Client) ConsulKV() *ConsulKV {
	return &ConsulKV{client: c}
}

// ConsulKVListOptions select the keys of a ConsulKV.List: the Variables
// path of the key space (consul/kv when empty), the prefix of the keys and
// the backend (auto when empty). The namespace is the one of the query
// options.
type ConsulKVListOptions struct {
	Path    string
	Prefix  string
	Backend string
}

// ConsulKVList is the answer of ConsulKV.List: the key space read, the
// backend the keys were read from and the keys sorted by key.
type ConsulKVList struct {
	Namespace string
	Path      string
	Prefix    string
	Backend   string
	Entries   []*ConsulKVListEntry
}

// ConsulKVListEntry is a key of the built-in Consul KV with its value, its
// flags (0 on the bus backend) and its modify index, an opaque token per
// key: the revision of the key on the bus backend, the modify index of its
// Variable on the variables backend.
type ConsulKVListEntry struct {
	Key         string
	Value       []byte
	Flags       uint64
	ModifyIndex uint64
}

// List reads the keys with a prefix of the built-in Consul KV
// (GET /v1/consul-kv). The token needs the Variables list capability on the
// prefix; the keys it may not read are left out.
func (k *ConsulKV) List(opts *ConsulKVListOptions, q *QueryOptions) (*ConsulKVList, *QueryMeta, error) {
	params := url.Values{}
	if opts != nil {
		for name, v := range map[string]string{"path": opts.Path, "prefix": opts.Prefix, "backend": opts.Backend} {
			if v != "" {
				params.Set(name, v)
			}
		}
	}
	endpoint := "/v1/consul-kv"
	if len(params) > 0 {
		endpoint += "?" + params.Encode()
	}
	var out ConsulKVList
	qm, err := k.client.query(endpoint, &out, q)
	if err != nil {
		return nil, nil, err
	}
	return &out, qm, nil
}
