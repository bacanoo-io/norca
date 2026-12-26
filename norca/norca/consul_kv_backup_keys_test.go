// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// TestConsulKV_BackupNotUTF8: a backup with keys that are no text restores
// them, by the server and through the request of the restore of a new cluster.
func TestConsulKV_BackupNotUTF8(t *testing.T) {
	ci.Parallel(t)
	s := newSealTest(t)
	keys := map[string]string{"app/db": "1", "app/\xfe": "2", "app/\xff": "3"}
	for k, v := range keys {
		ok, err := s.put("", "default", k, v, nil)
		must.NoError(t, err)
		must.True(t, ok)
	}
	b, err := s.srv.backupConsulKV(t.Context())
	must.NoError(t, err)

	check := func(restore func(*consulkv.Export) error) {
		t.Helper()
		for k := range keys {
			_, err := s.delete("", "default", k, false, nil)
			must.NoError(t, err)
		}
		export, err := consulkv.Decode(bytes.NewReader(b))
		must.NoError(t, err)
		must.NoError(t, restore(export))
		for k, v := range keys {
			must.Eq(t, v, s.value(k))
		}
		resp, err := s.get("", "default", "", true, 0)
		must.NoError(t, err)
		must.Len(t, len(keys), resp.Entries)
	}
	check(func(e *consulkv.Export) error { return s.srv.importConsulKV(t.Context(), e.Entries, true) })
	check(func(e *consulkv.Export) error {
		// The request goes through JSON, from the command to the agent.
		var args structs.ConsulKVRestoreRequest
		for _, en := range e.Entries {
			args.Entries = append(args.Entries, &structs.ConsulKVRestoreEntry{
				Namespace: en.Namespace, Path: en.Path, Key: en.Key, Value: en.Value,
				BusKey: consulkv.BusKey(en.Namespace, en.Path, en.Key),
			})
		}
		body, err := json.Marshal(&args)
		must.NoError(t, err)
		var got structs.ConsulKVRestoreRequest
		must.NoError(t, json.Unmarshal(body, &got))
		got.Region = "global"
		var resp structs.ConsulKVRestoreResponse
		return s.srv.RPC("Operator.ConsulKVRestore", &got, &resp)
	})

	var resp structs.ConsulKVRestoreResponse
	err = s.srv.RPC("Operator.ConsulKVRestore", &structs.ConsulKVRestoreRequest{
		Entries:      []*structs.ConsulKVRestoreEntry{{Key: "a", BusKey: "default.a"}},
		WriteRequest: structs.WriteRequest{Region: "global"},
	}, &resp)
	must.ErrorContains(t, err, "default.a")
	must.Eq(t, "1", s.value("app/db"))
}
