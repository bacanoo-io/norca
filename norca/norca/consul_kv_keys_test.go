// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"net/http"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// TestConsulKV_KeyTooLong: a request with a key that the bus cannot carry is
// refused, and the Consul KV goes on working for the others.
func TestConsulKV_KeyTooLong(t *testing.T) {
	ci.Parallel(t)
	s := newSealTest(t)
	ok, err := s.put("", "default", "app/db", "v", nil)
	must.NoError(t, err)
	must.True(t, ok)

	long := strings.Repeat("k", 5000)
	for name, call := range map[string]func() error{
		"get":     func() error { _, err := s.get("", "default", long, false, 0); return err },
		"list":    func() error { _, err := s.get("", "default", long+"/", true, 0); return err },
		"put":     func() error { _, err := s.put("", "default", long, "v", nil); return err },
		"path":    func() error { _, err := s.putPath("", "default", long, "app/db", "v", nil); return err },
		"delete":  func() error { _, err := s.delete("", "default", long, false, nil); return err },
		"recurse": func() error { _, err := s.delete("", "default", long+"/", true, nil); return err },
		"lookup":  func() error { _, err := s.srv.consulKVLookup("default", "consul/kv", long); return err },
		"bus list": func() error {
			_, _, err := s.srv.consulKVListBus("default", "consul/kv", long+"/")
			return err
		},
	} {
		code, msg, coded := structs.CodeFromRPCCodedErr(call())
		must.True(t, coded, must.Sprint(name))
		must.Eq(t, http.StatusBadRequest, code, must.Sprint(name))
		must.StrContains(t, msg, "too long", must.Sprint(name))
		must.Eq(t, "v", s.value("app/db"), must.Sprint(name))
	}

	// A restore with such a key changes nothing.
	err = s.srv.importConsulKV(t.Context(), []*consulkv.Entry{
		{Namespace: "default", Path: consulkv.DefaultPath, Key: "new", Value: []byte("n")},
		{Namespace: "default", Path: consulkv.DefaultPath, Key: long, Value: []byte("n")},
	}, true)
	must.ErrorIs(t, err, consulkv.ErrKeyTooLong)
	must.Eq(t, "v", s.value("app/db"))
}

// TestConsulKV_ClosedConnection: a connection to the bus that is closed for
// good is replaced by the next request.
func TestConsulKV_ClosedConnection(t *testing.T) {
	ci.Parallel(t)
	s := newSealTest(t)
	ok, err := s.put("", "default", "app/db", "v", nil)
	must.NoError(t, err)
	must.True(t, ok)

	s.srv.consulKV.l.Lock()
	s.srv.consulKV.nc.Close()
	s.srv.consulKV.l.Unlock()
	must.Eq(t, "v", s.value("app/db"))
}
