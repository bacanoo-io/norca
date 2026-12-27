// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

// TestSecurityOpts_CredentialSpec checks the option for the domain account of a Windows
// container, which needs no permission.
func TestSecurityOpts_CredentialSpec(t *testing.T) {
	ci.Parallel(t)
	task := &drivers.TaskConfig{Name: "web", AllocDir: t.TempDir()}
	for opt, free := range map[string]bool{
		"credentialspec=file://web.json":                   true,
		"credentialspec=file://team/web.json":              true,
		"credentialspec=registry://web":                    true,
		`credentialspec=raw://{"CmsPlugins":["a"],"b":""}`: true,
		"CredentialSpec=File://web.json":                   true,

		"credentialspec=":                      false,
		"credentialspec=web.json":              false,
		"credentialspec=file://":               false,
		"credentialspec=raw://":                false,
		"credentialspec=config://web":          false,
		"credentialspec=http://web":            false,
		"credentialspec=unconfined":            false,
		`credentialspec=file://..\other.json`:  false,
		"credentialspec=file://a/../../b.json": false,
		`credentialspec=file://C:\other.json`:  false,
		`credentialspec=file://\\host\share\a`: false,
		`credentialspec=file://\other.json`:    false,
		"credentialspec=file://NUL":            false,
		"credentialspecs=file://web.json":      false,
		"seccomp=unconfined":                   false,
		"label=disable":                        false,
	} {
		out, err := new(DriverConfig).securityOpts(task, []string{opt})
		if free {
			must.NoError(t, err, must.Sprint(opt))
			must.Eq(t, []string{opt}, out)
		} else {
			must.ErrorContains(t, err, "allow_privileged", must.Sprint(opt))
		}
	}
}
