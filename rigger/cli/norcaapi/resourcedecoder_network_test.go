// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
)

// The files of the network kinds of the tests.
const (
	dbNetworkFile    = "db.network.hcl"
	adminNetworkFile = "no-metadata.admin-network.hcl"
	webIntentionFile = "web-db.intention.hcl"
)

// A network policy of a module is decoded as norca network-policy apply
// reads its file: the attributes and blocks of the block at the top, named
// by the label unless it has a name, in the namespace of the release unless
// it names one.
func TestResourceDecoder_NetworkPolicy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  string
		want *api.NetworkPolicy
	}{
		{
			name: "named by the label",
			src: `network_policy "db" {
  description = "db of ${rigger.release}"

  selector {
    app = "db"
  }

  ingress {
    from {
      selector {
        app = "storefront"
      }
    }
    ports = ["5432/tcp"]
  }

  enforcement = "best_effort"
}
`,
			want: &api.NetworkPolicy{
				Name: "db", Namespace: install.Namespace, Description: "db of " + install.Release,
				Selector: map[string]string{"app": "db"},
				Ingress: []*api.NetworkPolicyRule{{
					Peers: []*api.NetworkPolicyPeer{{Selector: map[string]string{"app": "storefront"}}},
					Ports: []string{"5432/tcp"},
				}},
				Enforcement: "best_effort",
			},
		},
		{
			name: "named by name in another namespace",
			src:  "network_policy \"db\" {\n  name         = \"db-${rigger.release}\"\n  namespace    = \"data\"\n  default_deny = [\"ingress\"]\n}\n",
			want: &api.NetworkPolicy{Name: "db-" + install.Release, Namespace: "data", DefaultDeny: []string{"ingress"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			r, diags := mapped(t, dbNetworkFile, tt.src)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if !reflect.DeepEqual(r.NetworkPolicy, tt.want) {
				t.Errorf("network policy = %+v, want %+v", r.NetworkPolicy, tt.want)
			}
		})
	}
}

// An admin network policy is decoded as norca network-policy apply -admin
// reads its file.
func TestResourceDecoder_AdminNetworkPolicy(t *testing.T) {
	t.Parallel()

	r, diags := mapped(t, adminNetworkFile, `admin_network_policy "no-metadata" {
  priority   = 10
  namespaces = ["*"]

  egress {
    name   = "metadata"
    action = "deny"

    to {
      cidr = ["169.254.169.254/32"]
    }
  }
}
`)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	want := &api.AdminNetworkPolicy{
		Name: "no-metadata", Priority: 10, Namespaces: []string{"*"},
		Egress: []*api.NetworkPolicyRule{{
			Name: "metadata", Action: "deny", Peers: []*api.NetworkPolicyPeer{{CIDR: []string{"169.254.169.254/32"}}},
		}},
	}
	if !reflect.DeepEqual(r.AdminNetworkPolicy, want) {
		t.Errorf("admin network policy = %+v, want %+v", r.AdminNetworkPolicy, want)
	}
}

// A service intention is the value of its block, its attributes the fields
// of the API type in snake case, in the namespace of the release unless it
// names one. It has no name: the label names it in the module only.
func TestReleaseResource_ServiceIntentionFormat(t *testing.T) {
	t.Parallel()

	r, diags := mapped(t, webIntentionFile, `intention "web-db" {
  source           = "storefront"
  source_namespace = "frontend"
  destination      = "db"
  action           = "allow"
  description      = "web to db"
}
`)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	want := &api.ServiceIntention{
		Namespace: install.Namespace, SourceNamespace: "frontend", Source: "storefront", Destination: "db",
		Action: "allow", Description: "web to db",
	}
	if !reflect.DeepEqual(r.ServiceIntention, want) {
		t.Errorf("intention = %+v, want %+v", r.ServiceIntention, want)
	}
}

// What Norca would not read is refused, and a copy of for_each or count
// needs a name of its own.
func TestResourceDecoder_NetworkKindsInvalid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, file, src, expected string
	}{
		{
			name: "a network policy with a field of admin policies", file: dbNetworkFile,
			src:      "network_policy \"db\" {\n  priority     = 1\n  default_deny = [\"ingress\"]\n}\n",
			expected: "only valid for admin network policies",
		},
		{
			name: "a network policy with an unknown attribute", file: dbNetworkFile,
			src:      "network_policy \"db\" {\n  bogus = 1\n}\n",
			expected: `"bogus" is not expected here`,
		},
		{
			name: "a copy of a network policy without a name", file: dbNetworkFile,
			src:      "network_policy \"db\" {\n  count        = 1\n  default_deny = [\"ingress\"]\n}\n",
			expected: "writes its name",
		},
		{
			name: "an admin network policy with a namespace", file: adminNetworkFile,
			src:      "admin_network_policy \"no-metadata\" {\n  namespace = \"prod\"\n}\n",
			expected: "not valid for admin network policies",
		},
		{
			name: "an intention with an unknown attribute", file: webIntentionFile,
			src:      "intention \"web-db\" {\n  source = \"storefront\"\n  destination = \"db\"\n  port = 1\n}\n",
			expected: "unknown attribute port",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, diags := mapped(t, tt.file, tt.src)
			if !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), tt.expected)
			}
		})
	}
}
