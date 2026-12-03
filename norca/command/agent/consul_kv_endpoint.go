// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"net/http"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// consulKVListBody is the answer of GET /v1/consul-kv: the key space read
// (the namespace, the Variables path and the prefix), the backend the keys
// were read from, and the keys sorted by key, each with its value (base64 in
// JSON), flags and modify index.
type consulKVListBody struct {
	Namespace string
	Path      string
	Prefix    string
	Backend   string
	Entries   []*structs.ConsulKVListEntry
}

// ConsulKVListRequest reads the keys of the built-in Consul KV of Norca with
// a prefix, from either backend.
//
//	GET /v1/consul-kv?namespace=default&path=consul/kv&prefix=app/&backend=auto
//
// backend is auto (the default: bus when the servers run a system bus, as
// the clients resolve it), bus or variables; path is consul/kv by default.
// The token needs the Variables list capability on the prefix; the keys it
// may not read are left out.
func (s *HTTPServer) ConsulKVListRequest(resp http.ResponseWriter, req *http.Request) (any, error) {
	if req.Method != http.MethodGet {
		return nil, CodedError(http.StatusMethodNotAllowed, ErrInvalidMethod)
	}

	q := req.URL.Query()
	args := structs.ConsulKVListRequest{Path: q.Get("path"), Prefix: q.Get("prefix"), Backend: q.Get("backend")}
	if done := s.parse(resp, req, &args.Region, &args.QueryOptions); done {
		return nil, nil
	}

	var reply structs.ConsulKVListResponse
	if err := s.agent.RPC(structs.ConsulKVListRPCMethod, &args, &reply); err != nil {
		return nil, err
	}
	setMeta(resp, &reply.QueryMeta)

	out := &consulKVListBody{
		Namespace: args.RequestNamespace(),
		Path:      reply.Path,
		Prefix:    args.Prefix,
		Backend:   reply.Backend,
		Entries:   reply.Entries,
	}
	if out.Entries == nil {
		out.Entries = make([]*structs.ConsulKVListEntry, 0)
	}
	return out, nil
}
