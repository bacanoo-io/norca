// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package acl

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/assert"
)

func TestParse(t *testing.T) {
	ci.Parallel(t)

	type tcase struct {
		Raw    string
		ErrStr string
		Expect *Policy
	}
	tcases := []tcase{
		{
			`
			namespace "default" {
				policy = "read"
			}
			`,
			"",
			&Policy{
				Namespaces: []*NamespacePolicy{
					{
						Name:   "default",
						Policy: PolicyRead,
						Capabilities: []string{
							NamespaceCapabilityListJobs,
							NamespaceCapabilityParseJob,
							NamespaceCapabilityReadJob,
							NamespaceCapabilityCSIListVolume,
							NamespaceCapabilityCSIReadVolume,
							NamespaceCapabilityReadJobScaling,
							NamespaceCapabilityListScalingPolicies,
							NamespaceCapabilityReadScalingPolicy,
							NamespaceCapabilityReadNetworkPolicy,
						},
					},
				},
			},
		},
		{
			`
			namespace "default" {
				policy = "read"
			}
			namespace "other" {
				policy = "write"
			}
			namespace "secret" {
				capabilities = ["deny", "read-logs"]
			}
			namespace "apps" {
				variables {
					path "jobs/write-does-not-imply-read-or-delete" {
						capabilities = ["write"]
					}
					path "project/read-implies-list" {
						capabilities = ["read"]
					}
					path "project/explicit" {
						capabilities = ["read", "list", "destroy"]
					}
				}
			}
			namespace "autoscaler" {
				policy = "scale"
			}
			host_volume "production-tls-*" {
				capabilities = ["mount-readonly"]
			}
			host_volume "staging-tls-*" {
				policy = "write"
			}
			node_pool "prod" {
				capabilities = ["read"]
			}
			node_pool "dev" {
				policy = "write"
			}
			agent {
				policy = "read"
			}
			node {
				policy = "write"
			}
			operator {
				policy = "deny"
			}
			quota {
				policy = "read"
			}
			plugin {
				policy = "read"
			}
			`,
			"",
			&Policy{
				Namespaces: []*NamespacePolicy{
					{
						Name:   "default",
						Policy: PolicyRead,
						Capabilities: []string{
							NamespaceCapabilityListJobs,
							NamespaceCapabilityParseJob,
							NamespaceCapabilityReadJob,
							NamespaceCapabilityCSIListVolume,
							NamespaceCapabilityCSIReadVolume,
							NamespaceCapabilityReadJobScaling,
							NamespaceCapabilityListScalingPolicies,
							NamespaceCapabilityReadScalingPolicy,
							NamespaceCapabilityReadNetworkPolicy,
						},
					},
					{
						Name:   "other",
						Policy: PolicyWrite,
						Capabilities: []string{
							NamespaceCapabilityListJobs,
							NamespaceCapabilityParseJob,
							NamespaceCapabilityReadJob,
							NamespaceCapabilityCSIListVolume,
							NamespaceCapabilityCSIReadVolume,
							NamespaceCapabilityReadJobScaling,
							NamespaceCapabilityListScalingPolicies,
							NamespaceCapabilityReadScalingPolicy,
							NamespaceCapabilityReadNetworkPolicy,
							NamespaceCapabilityScaleJob,
							NamespaceCapabilitySubmitJob,
							NamespaceCapabilityDispatchJob,
							NamespaceCapabilityReadLogs,
							NamespaceCapabilityReadFS,
							NamespaceCapabilityAllocExec,
							NamespaceCapabilityAllocLifecycle,
							NamespaceCapabilityCSIMountVolume,
							NamespaceCapabilityCSIWriteVolume,
							NamespaceCapabilitySubmitMetrics,
						},
					},
					{
						Name: "secret",
						Capabilities: []string{
							NamespaceCapabilityDeny,
							NamespaceCapabilityReadLogs,
						},
					},
					{
						Name: "apps",
						Variables: &VariablesPolicy{
							Paths: []*VariablesPathPolicy{
								{
									PathSpec:     "jobs/write-does-not-imply-read-or-delete",
									Capabilities: []string{VariablesCapabilityWrite},
								},
								{
									PathSpec: "project/read-implies-list",
									Capabilities: []string{
										VariablesCapabilityRead,
										VariablesCapabilityList,
									},
								},
								{
									PathSpec: "project/explicit",
									Capabilities: []string{
										VariablesCapabilityRead,
										VariablesCapabilityList,
										VariablesCapabilityDestroy,
									},
								},
							},
						},
					},
					{
						Name:   "autoscaler",
						Policy: PolicyScale,
						Capabilities: []string{
							NamespaceCapabilityListScalingPolicies,
							NamespaceCapabilityReadScalingPolicy,
							NamespaceCapabilityReadJobScaling,
							NamespaceCapabilityScaleJob,
						},
					},
				},
				HostVolumes: []*HostVolumePolicy{
					{
						Name:         "production-tls-*",
						Capabilities: []string{"mount-readonly"},
					},
					{
						Name:   "staging-tls-*",
						Policy: "write",
						Capabilities: []string{
							"mount-readonly",
							"mount-readwrite",
						},
					},
				},
				NodePools: []*NodePoolPolicy{
					{
						Name:         "prod",
						Capabilities: []string{"read"},
					},
					{
						Name:         "dev",
						Policy:       "write",
						Capabilities: []string{"delete", "read", "write"},
					},
				},
				Agent: &AgentPolicy{
					Policy: PolicyRead,
				},
				Node: &NodePolicy{
					Policy: PolicyWrite,
				},
				Operator: &OperatorPolicy{
					Policy: PolicyDeny,
				},
				Quota: &QuotaPolicy{
					Policy: PolicyRead,
				},
				Plugin: &PluginPolicy{
					Policy: PolicyRead,
				},
			},
		},
		{
			`
			{
				"namespace": [
					{
						"default": {
							"policy": "read"
						},
					},
					{
						"other": {
							"policy": "write"
						},
					},
					{
						"secret": {
							"capabilities": [
								"deny",
								"read-logs"
							]
						}
					},
					{
						"apps": {
							"variables": [
								{
									"path": [
										{
											"jobs/write-does-not-imply-read-or-delete": {
												"capabilities": ["write"],
											},
										},
										{
											"project/read-implies-list": {
												"capabilities": ["read"],
											},
										},
										{
											"project/explicit": {
												"capabilities": ["read", "list", "destroy"],
											},
										},
									],
								},
							],
						},
					},
					{
						"autoscaler": {
							"policy": "scale"
						},
					},
				],
				"host_volume": [
					{
						"production-tls-*": {
							"capabilities": ["mount-readonly"]
						}
					},
					{
						"staging-tls-*": {
							"policy": "write"
						}
					}
				],
				"node_pool": [
					{
						"prod": {
							"capabilities": ["read"]
						}
					},
					{
						"dev": {
							"policy": "write"
						}
					}
				],
				"agent": {
					"policy": "read"
				},
				"node": {
					"policy": "write"
				},
				"operator": {
					"policy": "deny"
				},
				"quota": {
					"policy": "read"
				},
				"plugin": {
					"policy": "read"
				}
			}`,
			"",
			&Policy{
				Namespaces: []*NamespacePolicy{
					{
						Name:   "default",
						Policy: PolicyRead,
						Capabilities: []string{
							NamespaceCapabilityListJobs,
							NamespaceCapabilityParseJob,
							NamespaceCapabilityReadJob,
							NamespaceCapabilityCSIListVolume,
							NamespaceCapabilityCSIReadVolume,
							NamespaceCapabilityReadJobScaling,
							NamespaceCapabilityListScalingPolicies,
							NamespaceCapabilityReadScalingPolicy,
							NamespaceCapabilityReadNetworkPolicy,
						},
					},
					{
						Name:   "other",
						Policy: PolicyWrite,
						Capabilities: []string{
							NamespaceCapabilityListJobs,
							NamespaceCapabilityParseJob,
							NamespaceCapabilityReadJob,
							NamespaceCapabilityCSIListVolume,
							NamespaceCapabilityCSIReadVolume,
							NamespaceCapabilityReadJobScaling,
							NamespaceCapabilityListScalingPolicies,
							NamespaceCapabilityReadScalingPolicy,
							NamespaceCapabilityReadNetworkPolicy,
							NamespaceCapabilityScaleJob,
							NamespaceCapabilitySubmitJob,
							NamespaceCapabilityDispatchJob,
							NamespaceCapabilityReadLogs,
							NamespaceCapabilityReadFS,
							NamespaceCapabilityAllocExec,
							NamespaceCapabilityAllocLifecycle,
							NamespaceCapabilityCSIMountVolume,
							NamespaceCapabilityCSIWriteVolume,
							NamespaceCapabilitySubmitMetrics,
						},
					},
					{
						Name: "secret",
						Capabilities: []string{
							NamespaceCapabilityDeny,
							NamespaceCapabilityReadLogs,
						},
					},
					{
						Name: "apps",
						Variables: &VariablesPolicy{
							Paths: []*VariablesPathPolicy{
								{
									PathSpec:     "jobs/write-does-not-imply-read-or-delete",
									Capabilities: []string{VariablesCapabilityWrite},
								},
								{
									PathSpec: "project/read-implies-list",
									Capabilities: []string{
										VariablesCapabilityRead,
										VariablesCapabilityList,
									},
								},
								{
									PathSpec: "project/explicit",
									Capabilities: []string{
										VariablesCapabilityRead,
										VariablesCapabilityList,
										VariablesCapabilityDestroy,
									},
								},
							},
						},
					},
					{
						Name:   "autoscaler",
						Policy: PolicyScale,
						Capabilities: []string{
							NamespaceCapabilityListScalingPolicies,
							NamespaceCapabilityReadScalingPolicy,
							NamespaceCapabilityReadJobScaling,
							NamespaceCapabilityScaleJob,
						},
					},
				},
				HostVolumes: []*HostVolumePolicy{
					{
						Name:         "production-tls-*",
						Capabilities: []string{"mount-readonly"},
					},
					{
						Name:   "staging-tls-*",
						Policy: "write",
						Capabilities: []string{
							"mount-readonly",
							"mount-readwrite",
						},
					},
				},
				NodePools: []*NodePoolPolicy{
					{
						Name:         "prod",
						Capabilities: []string{"read"},
					},
					{
						Name:         "dev",
						Policy:       "write",
						Capabilities: []string{"delete", "read", "write"},
					},
				},
				Agent: &AgentPolicy{
					Policy: PolicyRead,
				},
				Node: &NodePolicy{
					Policy: PolicyWrite,
				},
				Operator: &OperatorPolicy{
					Policy: PolicyDeny,
				},
				Quota: &QuotaPolicy{
					Policy: PolicyRead,
				},
				Plugin: &PluginPolicy{
					Policy: PolicyRead,
				},
			},
		},
		{
			`
			namespace "default" {
				policy = "foo"
			}
			`,
			"Invalid namespace policy",
			nil,
		},
		{
			`
			namespace {
				policy = "read"
			}
			`,
			"Invalid namespace name",
			nil,
		},
		{
			`
			{
				"namespace": [
					{
						"": {
							"policy": "read"
						}
					}
				]
			}
			`,
			"Invalid namespace name",
			nil,
		},
		{
			`
			namespace "dev" {
			  variables "*" {
			      capabilities = ["read", "write"]
			  }
			}
			`,
			"Invalid variable policy: no variable paths in namespace dev",
			nil,
		},
		{
			`
			namespace "dev" {
				policy = "read"

				variables {
					path {}
					path "nomad/jobs/example" {
						capabilities = ["read"]
					}
				}
			}
			`,
			"Invalid missing variable path in namespace",
			nil,
		},
		{
			`
			{
				"namespace": [
					{
						"dev": {
							"policy": "read",
							"variables": [
								{
									"paths": [
										{
											"": {
												"capabilities": ["read"]
											}
										}
									]
								]
							]
						}
					}
				]
			}
			`,
			"no variable paths in namespace dev",
			nil,
		},
		{
			`
			namespace "default" {
				capabilities = ["deny", "foo"]
			}
			`,
			"Invalid namespace capability",
			nil,
		},
		{
			`namespace {}`,
			"invalid acl policy",
			nil,
		},
		{
			`
			agent {
				policy = "foo"
			}
			`,
			"Invalid agent policy",
			nil,
		},
		{
			`
			node {
				policy = "foo"
			}
			`,
			"Invalid node policy",
			nil,
		},
		{
			`
			operator {
				policy = "foo"
			}
			`,
			"Invalid operator policy",
			nil,
		},
		{
			`
			quota {
				policy = "foo"
			}
			`,
			"Invalid quota policy",
			nil,
		},
		{
			`
			{
				"Name": "my-policy",
				"Description": "This is a great policy",
				"Rules": "anything"
			}
			`,
			`unknown block "Name"`,
			nil,
		},
		{
			`
			namespace "has a space"{
				policy = "read"
			}
			`,
			"Invalid namespace name",
			nil,
		},
		{
			`
			namespace "default" {
				capabilities = ["sentinel-override"]
			}
			`,
			"",
			&Policy{
				Namespaces: []*NamespacePolicy{
					{
						Name:   "default",
						Policy: "",
						Capabilities: []string{
							NamespaceCapabilitySentinelOverride,
						},
					},
				},
			},
		},
		{
			`
			namespace "default" {
				capabilities = ["submit-recommendation"]
			}
			`,
			"",
			&Policy{
				Namespaces: []*NamespacePolicy{
					{
						Name:   "default",
						Policy: "",
						Capabilities: []string{
							NamespaceCapabilitySubmitRecommendation,
						},
					},
				},
			},
		},
		{
			`
			node_pool "pool-read-only" {
				policy = "read"
			}

			node_pool "pool-read-write" {
				policy = "write"
			}

			node_pool "pool-read-upsert" {
				policy = "read"
				capabilities = ["write"]
			}

			node_pool "pool-multiple-capabilities" {
				policy = "read"
				capabilities = ["write", "delete"]
			}

			node_pool "pool-deny-policy" {
				policy = "deny"
				capabilities = ["write"]
			}

			node_pool "pool-deny-capability" {
				capabilities = ["deny", "read"]
			}

			node_pool "pool-*" {
				policy = "read"
			}
			`,
			"",
			&Policy{
				NodePools: []*NodePoolPolicy{
					{
						Name:   "pool-read-only",
						Policy: PolicyRead,
						Capabilities: []string{
							NodePoolCapabilityRead,
						},
					},
					{
						Name:   "pool-read-write",
						Policy: PolicyWrite,
						Capabilities: []string{
							NodePoolCapabilityDelete,
							NodePoolCapabilityRead,
							NodePoolCapabilityWrite,
						},
					},
					{
						Name:   "pool-read-upsert",
						Policy: PolicyRead,
						Capabilities: []string{
							NodePoolCapabilityWrite,
							NodePoolCapabilityRead,
						},
					},
					{
						Name:   "pool-multiple-capabilities",
						Policy: PolicyRead,
						Capabilities: []string{
							NodePoolCapabilityWrite,
							NodePoolCapabilityDelete,
							NodePoolCapabilityRead,
						},
					},
					{
						Name:   "pool-deny-policy",
						Policy: PolicyDeny,
						Capabilities: []string{
							NodePoolCapabilityWrite,
							NodePoolCapabilityDeny,
						},
					},
					{
						Name:   "pool-deny-capability",
						Policy: "",
						Capabilities: []string{
							NodePoolCapabilityDeny,
							NodePoolCapabilityRead,
						},
					},
					{
						Name:   "pool-*",
						Policy: PolicyRead,
						Capabilities: []string{
							NodePoolCapabilityRead,
						},
					},
				},
			},
		},
		{
			`
			node_pool "" {
			}
			`,
			"Invalid node pool name",
			nil,
		},
		{
			`
			node_pool "pool%" {
			}
			`,
			"Invalid node pool name",
			nil,
		},
		{
			`
			node_pool "my-pool" {
				capabilities = ["read", "invalid"]
			}
			`,
			"Invalid node pool capability",
			nil,
		},
		{
			`
			node_pool {
				policy = "read"
			}
			`,
			"Invalid node pool name",
			nil,
		},
		{
			`
			{
				"node_pool": [
					{
						"": {
							"policy": "read"
						}
					}
				]
			}
			`,
			"Invalid node pool name",
			nil,
		},
		{
			`
			host_volume "production-tls-*" {
				capabilities = ["mount-readonly"]
			}
			`,
			"",
			&Policy{
				HostVolumes: []*HostVolumePolicy{
					{
						Name:   "production-tls-*",
						Policy: "",
						Capabilities: []string{
							HostVolumeCapabilityMountReadOnly,
						},
					},
				},
			},
		},
		{
			`
			host_volume "production-tls-*" {
				capabilities = ["mount-readwrite"]
			}
			`,
			"",
			&Policy{
				HostVolumes: []*HostVolumePolicy{
					{
						Name:   "production-tls-*",
						Policy: "",
						Capabilities: []string{
							HostVolumeCapabilityMountReadWrite,
						},
					},
				},
			},
		},
		{
			`
			host_volume "volume has a space" {
				capabilities = ["mount-readwrite"]
			}
			`,
			"Invalid host volume name",
			nil,
		},
		{
			`
			host_volume {
				policy = "read"
			}
			`,
			"Invalid host volume name",
			nil,
		},
		{
			`
			{
				"host_volume": [
					{
						"": {
							"policy": "read"
						}
					}
				]
			}
			`,
			"Invalid host volume name",
			nil,
		},
		{
			`
			plugin {
				policy = "list"
			}
			`,
			"",
			&Policy{
				Plugin: &PluginPolicy{
					Policy: PolicyList,
				},
			},
		},
		{
			`
			plugin {
				policy = "reader"
			}
			`,
			"Invalid plugin policy",
			nil,
		},
	}

	for idx, tc := range tcases {
		t.Run(fmt.Sprintf("%d", idx), func(t *testing.T) {
			p, err := Parse(tc.Raw)
			if err != nil {
				if tc.ErrStr == "" {
					t.Fatalf("Unexpected err: %v", err)
				}
				if !strings.Contains(err.Error(), tc.ErrStr) {
					t.Fatalf("Unexpected err: %v", err)
				}
				return
			}
			if err == nil && tc.ErrStr != "" {
				t.Fatalf("Missing expected err")
			}
			tc.Expect.Raw = tc.Raw
			assert.EqualValues(t, tc.Expect, p)
		})
	}
}

func TestParse_SubmitMetricsCapability(t *testing.T) {
	ci.Parallel(t)

	p, err := Parse(`namespace "default" { capabilities = ["submit-metrics"] }`)
	assert.NoError(t, err)
	if assert.Len(t, p.Namespaces, 1) {
		assert.Equal(t, []string{NamespaceCapabilitySubmitMetrics}, p.Namespaces[0].Capabilities)
	}
}

func TestExpandNamespacePolicy_SubmitMetrics(t *testing.T) {
	ci.Parallel(t)

	assert.Contains(t, expandNamespacePolicy(PolicyWrite), NamespaceCapabilitySubmitMetrics)
	assert.NotContains(t, expandNamespacePolicy(PolicyRead), NamespaceCapabilitySubmitMetrics)
	assert.NotContains(t, expandNamespacePolicy(PolicyScale), NamespaceCapabilitySubmitMetrics)
}

func TestParse_BadInput(t *testing.T) {
	ci.Parallel(t)

	inputs := []string{
		`namespace "\500" {}`,
	}

	for i, c := range inputs {
		t.Run(fmt.Sprintf("%d: %v", i, c), func(t *testing.T) {
			_, err := Parse(c)
			assert.Error(t, err)
		})
	}
}

// TestParse_Blocks asserts that a policy with an unknown top-level block, or
// with a block without a label given twice, is refused, and that labeled
// blocks may repeat a label.
func TestParse_Blocks(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name  string
		rules string
		err   string
	}{
		{
			name:  "misspelled block",
			rules: `agent { policy = "read" }` + "\n" + `opertor { policy = "write" }`,
			err:   `unknown block "opertor"`,
		},
		{
			name:  "block without a label twice",
			rules: `node { policy = "read" }` + "\n" + `node { policy = "write" }`,
			err:   "block node is given more than once",
		},
		{
			name:  "agent block twice",
			rules: `agent { policy = "read" }` + "\n" + `agent { policy = "write" }`,
			err:   "block agent is given more than once",
		},
		{
			name:  "labeled block twice with the same label",
			rules: `namespace "default" { policy = "read" }` + "\n" + `namespace "default" { policy = "write" }`,
		},
		{
			name:  "labeled blocks with different labels",
			rules: `namespace "default" { policy = "read" }` + "\n" + `namespace "web" { policy = "write" }`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.rules)
			if tc.err == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.err)
		})
	}
}

// TestParse_RepeatedLabelsAddUp asserts that two blocks with the same label
// are both kept, and that the ACL built from the policy grants the
// capabilities of both, not only those of the last one.
func TestParse_RepeatedLabelsAddUp(t *testing.T) {
	ci.Parallel(t)

	policy, err := Parse(`
namespace "default" {
  capabilities = ["list-jobs"]
}
host_volume "data" {
  capabilities = ["mount-readonly"]
}
namespace "default" {
  capabilities = ["submit-job"]
}
host_volume "data" {
  capabilities = ["mount-readwrite"]
}
`)
	must.NoError(t, err)
	must.Len(t, 2, policy.Namespaces)
	must.Len(t, 2, policy.HostVolumes)

	acl, err := NewACL(false, []*Policy{policy})
	must.NoError(t, err)

	for _, op := range []string{NamespaceCapabilityListJobs, NamespaceCapabilitySubmitJob} {
		must.True(t, acl.AllowNamespaceOperation("default", op), must.Sprint(op))
	}
	must.False(t, acl.AllowNamespaceOperation("default", NamespaceCapabilityReadLogs))
	for _, op := range []string{HostVolumeCapabilityMountReadOnly, HostVolumeCapabilityMountReadWrite} {
		must.True(t, acl.AllowHostVolumeOperation("data", op), must.Sprint(op))
	}
}

// Policies are nested a few levels. A deeper text is refused before it gets to
// the parser, which calls itself for each level and would end the program.
func TestParse_Nesting(t *testing.T) {
	ci.Parallel(t)

	deep := func(n int) string { return strings.Repeat("[", n) + strings.Repeat("]", n) }
	for name, rules := range map[string]string{
		"lists":          `x = ` + deep(5_000_000),
		"blocks":         strings.Repeat("a { ", 3_000_000) + strings.Repeat("}", 3_000_000),
		"json":           `{"x":` + deep(5_000_000) + `}`,
		"hidden closers": `x = ` + strings.Repeat(`["]",`, 5_000_000),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(rules)
			must.ErrorContains(t, err, "nested too deep")
		})
	}

	// Any number of blocks beside each other is fine, and so is a bracket in a
	// text.
	var many strings.Builder
	for i := range 500 {
		fmt.Fprintf(&many, "namespace \"n%d-*\" {\n  policy = \"read\"\n  # [[[\n  variables {\n    path \"a/%s\" { capabilities = [\"read\"] }\n  }\n}\n", i, strings.Repeat("{", 200))
	}
	_, err := Parse(many.String())
	must.NoError(t, err)
}

// TestParseStrict asserts that rules that are about to be stored are refused
// when a key of a nested block is not known or a value is given twice, and
// that Parse still reads such rules, as they may be stored already.
func TestParseStrict(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name  string
		rules string
		err   string
	}{
		{name: "empty"},
		{
			name:  "misspelled key of a namespace",
			rules: `namespace "default" { policy = "write", capabilties = ["deny"] }`,
			err:   `unknown key "capabilties" in namespace "default"`,
		},
		{
			name: "misspelled block of the variables",
			rules: `namespace "default" {
  variables {
    path "*" { capabilities = ["read"] }
    paht "secret/*" { capabilities = ["deny"] }
  }
}`,
			err: `unknown key "paht" in variables of namespace "default"`,
		},
		{
			name: "misspelled key of a path, in the second block of variables",
			rules: `namespace "default" {
  variables { path "*" { capabilities = ["read"] } }
  variables { path "secret/*" { capabilities = ["read"], capability = ["deny"] } }
}`,
			err: `unknown key "capability" in path "secret/*"`,
		},
		{
			name:  "misspelled key of a block without a label",
			rules: `agent { policy = "read", polcy = "deny" }`,
			err:   `unknown key "polcy" in agent of the policy`,
		},
		{
			name:  "policy twice",
			rules: `namespace "default" { policy = "deny", policy = "write" }`,
			err:   `policy is given more than once in namespace "default"`,
		},
		{
			name:  "policy twice in other cases",
			rules: `host_volume "data" { policy = "deny", Policy = "write" }`,
			err:   `policy is given more than once in host_volume "data"`,
		},
		{
			name: "network policy rule twice",
			rules: `namespace "default" {
  network_policy { policy = "deny" }
  network_policy { policy = "write" }
}`,
			err: `policy is given more than once in network_policy of namespace "default"`,
		},
		{
			name:  "policy twice in JSON",
			rules: `{"namespace": {"default": {"policy": "deny", "policy": "write"}}}`,
			err:   `policy is given more than once in namespace "default"`,
		},
		{
			name:  "misspelled key in JSON",
			rules: `{"namespace": {"default": {"policy": "write", "variables": {"path": {"*": {"capability": ["deny"]}}}}}}`,
			err:   `unknown key "capability" in path "*"`,
		},
		{
			name: "every block",
			rules: `
namespace "default" {
  policy       = "read"
  capabilities = ["submit-job"]
  capabilities = ["read-logs"]
  variables {
    path "a" { capabilities = ["read"] }
    path "b" { capabilities = ["deny"] }
  }
  variables { path "c" { capabilities = ["list"] } }
  object "cert.norca.io/Certificate" { policy = "read" }
  network_policy { policy = "write" }
  secret "db/*" { capabilities = ["read-secret"] }
}
namespace "default" { policy = "write" }
node_pool "gpu" {
  policy       = "read"
  capabilities = ["write"]
}
host_volume "data" { policy = "write" }
agent     { policy = "read" }
node      { policy = "read" }
operator  { policy = "read" }
quota     { policy = "read" }
plugin    { policy = "list" }
admission { policy = "read" }
backup    { policy = "read" }
bus {
  subscribe = ["a.>"]
  publish   = ["a.b"]
}
cdc {
  receive = ["a.>"]
  leaf    = true
}`,
		},
		{
			name: "every nested block in JSON",
			rules: `{
  "namespace": {
    "default": {
      "policy": "read",
      "variables": {"path": {"a": {"capabilities": ["read"]}, "b": {"capabilities": ["deny"]}}},
      "secret": {"db/*": {"capabilities": ["read-secret"]}},
      "network_policy": {"policy": "read"}
    },
    "web": {"network_policy": {"policy": "write"}}
  },
  "agent": {"policy": "read"}
}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lenient, err := Parse(tc.rules)
			must.NoError(t, err)
			strict, err := ParseStrict(tc.rules)
			if tc.err != "" {
				must.ErrorContains(t, err, tc.err)
				return
			}
			must.NoError(t, err)
			must.Eq(t, lenient, strict)
		})
	}

	_, err := ParseStrict(`namespace "default" { policy = "nothing" }`)
	must.ErrorContains(t, err, "Invalid namespace policy")
}

// TestParseStrict_JSONOnlyNestedBlocks asserts that a block in JSON that has
// nothing but nested blocks is refused: the decoder takes the capabilities on a
// path for capabilities on the whole namespace.
func TestParseStrict_JSONOnlyNestedBlocks(t *testing.T) {
	ci.Parallel(t)

	_, err := ParseStrict(`{"namespace": {"default": {"secret": {"db/*": {"capabilities": ["read-secret"]}}}}}`)
	must.ErrorContains(t, err, `namespace "default" has only nested blocks`)

	// What the error proposes
	policy, err := ParseStrict(`{"namespace": {"default": {"capabilities": [], "secret": {"db/*": {"capabilities": ["read-secret"]}}}}}`)
	must.NoError(t, err)
	acl, err := NewACL(false, []*Policy{policy})
	must.NoError(t, err)
	must.True(t, acl.AllowSecretOperation("default", "db/x", NamespaceCapabilityReadSecret))
	must.False(t, acl.AllowSecretOperation("default", "other", NamespaceCapabilityReadSecret))
}
