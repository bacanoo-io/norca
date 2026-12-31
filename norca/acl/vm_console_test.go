// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package acl

import (
	"fmt"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// The console of a VM is a login at the machine, so only the right itself gives it.
func TestVMConsole_OnlyByItself(t *testing.T) {
	ci.Parallel(t)
	allowed := func(rules string) bool {
		t.Helper()
		policy, err := ParseStrict(rules)
		must.NoError(t, err)
		acl, err := NewACL(false, []*Policy{policy})
		must.NoError(t, err)
		return acl.AllowNsOp("prod", NamespaceCapabilityVMConsole)
	}
	for _, shorthand := range []string{PolicyDeny, PolicyRead, PolicyWrite, PolicyScale} {
		must.False(t, allowed(fmt.Sprintf(`namespace "*" { policy = %q }`, shorthand)), must.Sprint(shorthand))
	}
	must.False(t, allowed(`namespace "prod" { capabilities = ["alloc-exec", "alloc-node-exec", "alloc-lifecycle", "submit-job"] }`))
	must.False(t, allowed(`namespace "test" { capabilities = ["vm-console"] }`))
	must.False(t, allowed(`namespace "prod" { capabilities = ["vm-console", "deny"] }`))
	must.False(t, allowed(`node { policy = "write" }`))
	must.False(t, allowed(`operator { policy = "write" }`))

	must.True(t, allowed(`namespace "prod" { capabilities = ["vm-console"] }`))
	must.True(t, allowed(`namespace "prod" {
	policy       = "read"
	capabilities = ["vm-console"]
}`))
	must.True(t, ManagementACL.AllowNsOp("prod", NamespaceCapabilityVMConsole))
}
