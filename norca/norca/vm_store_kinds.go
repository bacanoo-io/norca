// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-memdb"
)

// The kind of the sources of images for the built-in VM driver. The servers
// register it like the kinds of certificates. The objects are written through
// the generic object API, with the checks of vm_store_checks.go.
//
// Object events are published as they are: a source has no login in it.

// vmStoreKindSchema is the JSON Schema of the sources of images. Its errors
// repeat an unknown key, so structs.DecodeVMStoreSpec refuses one before it: it
// is the key of a later version, or a mistake. A source has no status.
const vmStoreKindSchema = `{
  "type": "object",
  "properties": {
    "spec": {
      "type": "object",
      "required": ["use", "type"],
      "properties": {
        "use": {"type": "string", "enum": ["images"]},
        "type": {"type": "string", "enum": ["https"]},
        "namespaces": {"type": "array", "minItems": 1, "maxItems": 1000, "items": {"type": "string", "minLength": 1, "maxLength": 128}},
        "default": {"type": "boolean", "default": false},
        "image": {
          "type": "object",
          "maxProperties": 1000,
          "additionalProperties": {
            "type": "object",
            "required": ["url", "checksum"],
            "properties": {
              "url": {"type": "string", "minLength": 1, "maxLength": 2048},
              "checksum": {"type": "string", "pattern": "^sha256:[0-9a-f]{64}$"},
              "format": {"type": "string", "enum": ["qcow2", "raw"], "default": "qcow2"}
            },
            "additionalProperties": false
          }
        },
        "blocked": {"type": "array", "maxItems": 1000, "items": {"type": "string", "pattern": "^sha256:[0-9a-f]{64}$"}}
      },
      "additionalProperties": false
    },
    "status": {
      "type": "object",
      "additionalProperties": false
    }
  }
}`

// vmStoreKinds returns the kind of the sources of images.
func vmStoreKinds() []*structs.ObjectKind {
	return []*structs.ObjectKind{{
		Group:       structs.VMGroup,
		Kind:        structs.VMStoreKind,
		Description: "Source of images for virtual machines, written by administrators and named by jobs (built in)",
		Namespaced:  false,
		Schema:      vmStoreKindSchema,
		Columns: []*structs.ObjectKindColumn{
			{Name: "Use", Path: "spec.use"},
			{Name: "Type", Path: "spec.type"},
			{Name: "Default", Path: "spec.default"},
		},
	}}
}

// isVMStoreKind reports whether the kind is the kind of the sources of
// images.
func isVMStoreKind(group, kind string) bool {
	return group == structs.VMGroup && kind == structs.VMStoreKind
}

// vmStoreOperator registers the kind. A source of images asks the servers
// for nothing by itself: they read it when a job names it.
type vmStoreOperator struct{}

func (vmStoreOperator) kinds() []*structs.ObjectKind { return vmStoreKinds() }

func (vmStoreOperator) reconcile(memdb.WatchSet) (time.Time, error) { return time.Time{}, nil }
