// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
)

// gpuPoolFile is the file of the node pool of the tests.
const gpuPoolFile = "gpu.pool.hcl"

// A node pool of a module is decoded as norca node pool apply reads its
// file: a node_pool block named by its label, or by a name attribute of the
// module, with its description, meta and scheduler configuration.
func TestResourceDecoder_NodePool(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
		want *api.NodePool
	}{
		{
			name: "named by the label",
			src: `node_pool "gpu" {
  description = "GPU nodes of ${rigger.release}"

  meta {
    tier = "gpu"
  }

  scheduler_config {
    scheduler_algorithm             = "spread"
    memory_oversubscription_enabled = true
  }
}
`,
			want: &api.NodePool{
				Name: "gpu", Description: "GPU nodes of " + install.Release, Meta: map[string]string{"tier": "gpu"},
				SchedulerConfiguration: &api.NodePoolSchedulerConfiguration{
					SchedulerAlgorithm: api.SchedulerAlgorithmSpread, MemoryOversubscriptionEnabled: new(true),
				},
			},
		},
		{
			name: "named by name",
			src:  "node_pool \"gpu\" {\n  name = \"gpu-${rigger.release}\"\n}\n",
			want: &api.NodePool{Name: "gpu-" + install.Release},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			r, diags := mapped(t, gpuPoolFile, tt.src)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if !reflect.DeepEqual(r.NodePool, tt.want) {
				t.Errorf("node pool = %+v, want %+v", r.NodePool, tt.want)
			}
		})
	}
}

// What norca node pool apply would not read is refused, and copies of
// for_each or count need a name of their own.
func TestResourceDecoder_NodePoolInvalid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, src, expected string
	}{
		{
			name:     "an unknown attribute",
			src:      "node_pool \"gpu\" {\n  nodes = 3\n}\n",
			expected: `"nodes" is not expected here`,
		},
		{
			name:     "a copy without a name",
			src:      "node_pool \"gpu\" {\n  count = 1\n}\n",
			expected: "writes its name",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, diags := mapped(t, gpuPoolFile, tt.src)
			if !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), tt.expected)
			}
		})
	}
}
