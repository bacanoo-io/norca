// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca/rigger/resource"
)

// kvEntrySpec is the value of a kv_entry block as the evaluation gives it:
// its key, and its value in base64 (value or value_base64 of the block).
type kvEntrySpec struct {
	Key         string `json:"key"`
	Namespace   string `json:"namespace"`
	Path        string `json:"path"`
	Backend     string `json:"backend"`
	ValueBase64 string `json:"value_base64"`
	Flags       uint64 `json:"flags"`
	CreateOnly  bool   `json:"create_only"`
}

// kvEntry maps the value of a kv_entry block onto the key of the release
// API: in the namespace of the release unless it names one. The servers
// check the key, the path, the backend and the limits of the backend. An
// error never holds the value.
func kvEntry(r resource.Resource, out *api.ReleaseResource, namespace string) error {
	var spec kvEntrySpec

	dec := json.NewDecoder(bytes.NewReader(r.Spec))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&spec); err != nil {
		return err
	}

	if spec.Key == "" {
		return errors.New("a kv_entry needs a key")
	}

	value, err := base64.StdEncoding.DecodeString(spec.ValueBase64)
	if err != nil {
		return errors.New("the value_base64 of a kv_entry is not standard base64")
	}

	if spec.Namespace == "" {
		spec.Namespace = namespace
	}

	*out.KVEntry = api.ReleaseKVEntry{
		Namespace: spec.Namespace, Path: spec.Path, Key: spec.Key, Value: value,
		Flags: spec.Flags, CreateOnly: spec.CreateOnly, Backend: spec.Backend,
	}

	return nil
}
