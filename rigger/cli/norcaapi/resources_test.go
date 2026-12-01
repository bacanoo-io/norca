// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca/rigger/resource"
)

// Kinds are what an engine of a Norca host takes: exactly the kinds the
// release API has a payload for, in the order the server applies them.
func TestKinds(t *testing.T) {
	t.Parallel()

	kinds := Kinds()

	if len(kinds) != len(payloads) {
		t.Errorf("Kinds() = %v, want the %d kinds of the payloads", kinds, len(payloads))
	}

	for _, k := range kinds {
		if _, ok := payloads[k]; !ok {
			t.Errorf("Kinds() has %s, which the release API has no payload for", k)
		}
	}

	order := resource.Builtin()
	if !slices.IsSortedFunc(kinds, func(a, b resource.Kind) int { return slices.Index(order, a) - slices.Index(order, b) }) {
		t.Errorf("Kinds() = %v, want them in the order %v", kinds, order)
	}

	if slices.Contains(kinds, "audit") {
		t.Error("Kinds() has audit, which the release API does not apply")
	}
}

// A job_acl that names a job and no namespace is bound to the job of that
// ID in the namespace of the release, as the postgres example writes it:
// Norca refuses a policy with a job ID and no namespace.
func TestReleaseResource_JobACLNamespace(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		spec string
		want api.JobACL
	}{
		{
			name: "job without namespace",
			spec: `{"name":"pg-backup","rules":"","job_acl":{"job_id":"pg-backup"}}`,
			want: api.JobACL{Namespace: "data", JobID: "pg-backup"},
		},
		{
			name: "namespace written",
			spec: `{"name":"pg-backup","rules":"","job_acl":{"namespace":"ops","job_id":"pg-backup"}}`,
			want: api.JobACL{Namespace: "ops", JobID: "pg-backup"},
		},
		{
			name: "no job",
			spec: `{"name":"pg-backup","rules":"","job_acl":{}}`,
			want: api.JobACL{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			r := resource.Resource{Kind: resource.KindACLPolicy, Name: "backup", Spec: json.RawMessage(tt.spec)}

			out, _, err := releaseResource(r, "data", nil)
			if err != nil {
				t.Fatal(err)
			}

			if got := out.ACLPolicy.JobACL; got == nil || *got != tt.want {
				t.Errorf("job_acl = %+v, want %+v", got, tt.want)
			}
		})
	}
}
