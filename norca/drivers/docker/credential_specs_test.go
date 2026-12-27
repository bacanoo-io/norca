// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"context"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/hclutils"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

// TestSecurityOpts_CredentialSpec checks which domain accounts a job may name for a Windows
// container. Docker gets the entry of the operator, never the spelling of the job.
func TestSecurityOpts_CredentialSpec(t *testing.T) {
	ci.Parallel(t)
	task := &drivers.TaskConfig{Name: "web", AllocDir: t.TempDir()}
	allow := []string{"file://Web.json", "file://team/db.json", `file://ops\a.json`, "registry://Web", `registry://a\b`}
	const raw = `raw://{"CmsPlugins":["ActiveDirectory"]}`
	for _, c := range []struct {
		opt  string
		want string // refused when empty
	}{
		{"credentialspec=file://Web.json", "credentialspec=file://Web.json"},
		{"credentialspec:file://Web.json", "credentialspec=file://Web.json"},
		{"CredentialSpec=File://wEB.JSON", "credentialspec=file://Web.json"},
		{`credentialspec=file://Team\DB.json`, "credentialspec=file://team/db.json"},
		{"credentialspec=file://ops/a.json", `credentialspec=file://ops\a.json`},
		{"credentialspec=registry://web", "credentialspec=registry://Web"},
		{"credentialspec=REGISTRY://Web", "credentialspec=registry://Web"},
		{`credentialspec=registry://A\B`, `credentialspec=registry://a\b`},

		{"credentialspec=file://other.json", ""},
		{"credentialspec=file://db.json", ""},
		{"credentialspec=file://team", ""},
		{"credentialspec=registry://db", ""},
		{"credentialspec=registry://a/b", ""},          // no path: another name
		{"credentialspec=registry://Web.json", ""},     // listed as a file
		{"credentialspec=file://Web", ""},              // listed in the registry
		{"credentialspec=file://./Web.json", ""},       // the rest is not the plain form
		{"credentialspec=file://team/../Web.json", ""}, //
		{`credentialspec=file://..\Web.json`, ""},
		{"credentialspec=file:///Web.json", ""},
		{`credentialspec=file://\Web.json`, ""},
		{`credentialspec=file://C:\Web.json`, ""},
		{"credentialspec=file://C:Web.json", ""},
		{`credentialspec=file://\\host\share\Web.json`, ""},
		{`credentialspec=file://\\?\C:\Web.json`, ""},
		{"credentialspec=file://team//db.json", ""},
		{"credentialspec=file://Web.json/", ""},
		{"credentialspec=file://Web.json.", ""},
		{"credentialspec=file://Web.json ", ""},
		{"credentialspec=file:// Web.json", ""},
		{"credentialspec= file://Web.json", ""},
		{"credentialspec =file://Web.json", ""},
		{"credentialspec=file://Web.json::$DATA", ""},
		{"credentialspec=file://Web.j\u017Fon", ""}, // a letter that only looks up as an s
		{"credentialspec=file://", ""},
		{"credentialspec=file:Web.json", ""},
		{"credentialspec=Web.json", ""},
		{"credentialspec=", ""},
		{"credentialspec=registry://", ""},
		{"credentialspec=config://Web", ""},
		{"credentialspec=http://Web", ""},
		{"credentialspec=raw://", ""},
		{"credentialspec=" + raw, ""},
		{"credentialspec=RAW" + raw[3:], ""},
	} {
		out, err := (&DriverConfig{AllowCredentialSpecs: allow}).securityOpts("windows", task, []string{c.opt})
		if c.want != "" {
			must.NoError(t, err, must.Sprint(c.opt))
			must.Eq(t, []string{c.want}, out)
		} else {
			must.ErrorContains(t, err, "allow_privileged", must.Sprint(c.opt))
		}

		// Nothing is listed by default, and on Linux the list allows nothing
		for _, d := range []struct {
			goos   string
			config DriverConfig
		}{{"windows", DriverConfig{}}, {"linux", DriverConfig{AllowCredentialSpecs: allow}}} {
			_, err := d.config.securityOpts(d.goos, task, []string{c.opt})
			must.ErrorContains(t, err, "allow_privileged", must.Sprint(d.goos, c.opt))
		}
	}

	_, err := new(DriverConfig).securityOpts("windows", task, []string{"credentialspec=file://Web.json"})
	must.ErrorContains(t, err, "allow_credential_specs")
	must.ErrorContains(t, err, "file://Web.json")

	// One that is allowed does not bring in the next one
	_, err = (&DriverConfig{AllowCredentialSpecs: allow}).securityOpts("windows", task,
		[]string{"credentialspec=file://Web.json", "credentialspec=file://other.json"})
	must.ErrorContains(t, err, "other.json")

	// A spec in the job can have a password for the plugin that gets the account
	_, err = new(DriverConfig).securityOpts("windows", task, []string{`credentialspec=raw://{"PluginInput":"hunter2"}`})
	must.ErrorContains(t, err, "allow_privileged")
	must.StrNotContains(t, err.Error(), "hunter2")
}

// TestSecurityOpts_CredentialSpec_privileged checks that allow_privileged needs no list.
func TestSecurityOpts_CredentialSpec_privileged(t *testing.T) {
	ci.Parallel(t)
	task := &drivers.TaskConfig{Name: "web", AllocDir: t.TempDir()}
	config := &DriverConfig{AllowPrivileged: true}
	for opt, want := range map[string]string{
		"credentialspec=file://web.json": "credentialspec=file://web.json",
		"credentialspec:registry://web":  "credentialspec=registry://web",
		`credentialspec=raw://{"a":1}`:   `credentialspec=raw://{"a":1}`,
	} {
		out, err := config.securityOpts("windows", task, []string{opt})
		must.NoError(t, err, must.Sprint(opt))
		must.Eq(t, []string{want}, out)
	}
}

func TestConfig_AllowCredentialSpecs(t *testing.T) {
	ci.Parallel(t)
	var parsed DriverConfig
	hclutils.NewConfigParser(configSpec).ParseHCL(t, `config { allow_credential_specs = ["file://a.json", "registry://b"] }`, &parsed)
	must.Eq(t, []string{"file://a.json", "registry://b"}, parsed.AllowCredentialSpecs)

	for value, valid := range map[string]bool{
		"file://web.json":           true,
		"file://team/web.json":      true,
		`file://team\web app.json`:  true,
		"file://m\u00fcller.json":   true,
		"registry://web":            true,
		`registry://team/a\b:c`:     true,
		"":                          false,
		"web.json":                  false,
		"file:web.json":             false,
		"File://web.json":           false,
		"file://":                   false,
		"registry://":               false,
		"registry:// web":           false,
		"registry://a\x00b":         false,
		`raw://{"CmsPlugins":[]}`:   false,
		"config://web":              false,
		"credentialspec=file://web": false,
		"file:///web.json":          false,
		`file://\web.json`:          false,
		`file://C:\web.json`:        false,
		"file://C:web.json":         false,
		`file://\\host\share\web`:   false,
		`file://\\?\C:\web.json`:    false,
		"file://../web.json":        false,
		`file://team\..\web.json`:   false,
		"file://./web.json":         false,
		"file://team//web.json":     false,
		"file://team/":              false,
		"file://web.json.":          false,
		"file://web.json ":          false,
		"file:// web.json":          false,
		"file://team /web.json":     false,
		"file://web.json:stream":    false,
		"file://*.json":             false,
		"file://web?.json":          false,
		"file://web\n.json":         false,
		"file://web\u0085.json":     false,
		"file://web\x7f.json":       false,
		"registry://web\u0085":      false,
		"file://NUL":                false, // devices of Windows, on every system
		"file://team/nul.json":      false,
		`file://aux.d\web.json`:     false,
		"file://com1 .json":         false,
		"file://LPT\u00b2.json":     false,
		"file://conin$":             false,
		"file://null.json":          true,
		"file://com10.json":         true,
		"file://web.nul":            true,
	} {
		config := DriverConfig{AllowCredentialSpecs: []string{"file://first.json", value}}
		var data []byte
		must.NoError(t, base.MsgPackEncode(&data, &config))
		ctx, cancel := context.WithCancel(context.Background())
		err := NewDockerDriver(ctx, testlog.HCLogger(t)).(*Driver).SetConfig(&base.Config{PluginConfig: data})
		cancel()
		if valid {
			must.NoError(t, err, must.Sprint(value))
		} else {
			must.ErrorContains(t, err, "allow_credential_specs", must.Sprint(value))
			must.ErrorContains(t, err, "entry 2", must.Sprint(value))
		}
	}

	// The agent writes the error to its output, and a refused entry can have a password in it
	for _, value := range []string{`raw://{"PluginInput":"hunter2"}`, `file://{"PluginInput":"hunter2"}`, "hunter2"} {
		err := validateAllowCredentialSpecs([]string{value})
		must.ErrorContains(t, err, "entry 1")
		must.StrNotContains(t, err.Error(), "hunter2")
	}
}
