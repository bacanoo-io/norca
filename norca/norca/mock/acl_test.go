// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package mock

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// Parallel tests share such lists.
func TestPolicies_KeepListOfCaller(t *testing.T) {
	ci.Parallel(t)

	for name, policy := range map[string]func(capabilities []string) string{
		"NamespacePolicy": func(capabilities []string) string {
			return NamespacePolicy("default", "", capabilities)
		},
		"NamespacePolicyWithVariables": func(capabilities []string) string {
			return NamespacePolicyWithVariables("default", "", capabilities, nil)
		},
		"VariablePolicy": func(capabilities []string) string {
			return VariablePolicy(map[string][]string{"*": capabilities})
		},
		"HostVolumePolicy": func(capabilities []string) string {
			return HostVolumePolicy("data", "", capabilities)
		},
	} {
		t.Run(name, func(t *testing.T) {
			capabilities := []string{"read", `"list"`}
			must.StrContains(t, policy(capabilities), `capabilities = ["read","list"]`)
			must.Eq(t, []string{"read", `"list"`}, capabilities)
		})
	}
}
