// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

func parseConfigText(t *testing.T, name, text string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	must.NoError(t, os.WriteFile(path, []byte(text), 0o600))
	return ParseConfigFile(path)
}

// A key that nothing reads, such as a misspelt one, stops the start. Its value
// would not be in force, and nobody would know.
func TestConfig_ParseConfigFile_UnknownKeys(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct{ hcl, err string }{
		{`vault { enabeld = true }`, "vault unexpected keys enabeld"},
		{`ui { enabeld = false }`, "ui unexpected keys enabeld"},
		{`ui { consul { url = "x" } }`, "consul.ui unexpected keys url"},
		{`ui { vault { url = "x" } }`, "vault.ui unexpected keys url"},
		{`ui { label { txt = "x" } }`, "label.ui unexpected keys txt"},
		{`ui { content_security_policy { image_src = ["x"] } }`, "content_security_policy.ui unexpected keys image_src"},
		{`limits { http_max_conn_per_client = 10 }`, "limits unexpected keys http_max_conn_per_client"},
		{`client { artifact { http_timeout = "1m" } }`, "artifact.client unexpected keys http_timeout"},
		{`client { drain_on_shutdown { dead_line = "1m" } }`, "drain_on_shutdown.client unexpected keys dead_line"},
		{`plugin "docker" { arg = ["x"] }`, "plugin.docker: unexpected keys arg"},
		{`plugin "docker" { arg = ["x"] config { gc { image = false } } }`, "plugin.docker: unexpected keys arg"},
	} {
		_, err := parseConfigText(t, "agent.hcl", tc.hcl)
		must.EqError(t, err, tc.err, must.Sprint(tc.hcl))
	}
}

// The known keys of these blocks are no unknown ones in JSON either, where HCL
// leaves some behind, nor is anything in the config of a plugin.
func TestConfig_ParseConfigFile_KnownKeys(t *testing.T) {
	ci.Parallel(t)
	const (
		vault    = `"vault": {"enabled": true, "address": "x", "namespace": "x", "task_token_ttl": "1h", "tls_skip_verify": true}`
		uiBlocks = `"consul": {"ui_url": "x"}, "vault": {"ui_url": "x"}, "label": {"text": "x", "background_color": "x", "text_color": "x"}`
		uiPolicy = `"content_security_policy": {"connect_src": ["x"], "default_src": ["x"], "form_action": ["x"], "frame_ancestors": ["x"], "img_src": ["x"], "script_src": ["x"], "style_src": ["x"]}`
		limits   = `"limits": {"https_handshake_timeout": "5s", "http_max_conns_per_client": 100}`
		artifact = `"artifact": {"http_read_timeout": "30m", "decompression_file_count_limit": 4096}`
		drain    = `"drain_on_shutdown": {"deadline": "1m", "force": true}`
		plugins  = `"plugin": {"docker": {"args": ["x"], "config": {"volumes": {"enabled": true}, "gc": {"image": false}}}, "raw_exec": {"config": {"enabled": true}}}`
	)
	for _, text := range []string{
		`{` + vault + `}`,
		`{"ui": {"enabled": true, ` + uiPolicy + `, ` + uiBlocks + `}}`,
		`{"ui": [{"enabled": true, "consul": [{"ui_url": "x"}]}]}`,
		`{` + limits + `}`,
		`{"client": {"enabled": true, ` + artifact + `, ` + drain + `}}`,
		`{` + plugins + `}`,
		`{"plugin": {"docker": {"config": {"allow_privileged": true, "gc": {"image": false}}}}}`,
		`{"plugin": [{"docker": [{"config": [{"gc": [{"image": false}]}]}]}]}`,
		`{"plugin": {"docker": {"args": ["x"], "config": {"a": {"b": {"c": {"d": 1}}, "e": 1}, "f": [{"g": 1}, {"g": 2}]}}}}`,
		`{"name": "x", ` + vault + `, "ui": {"enabled": true, ` + uiBlocks + `}, ` + limits + `, "client": {"enabled": true, ` + artifact + `, ` + drain + `}, ` + plugins + `}`,
	} {
		_, err := parseConfigText(t, "agent.json", text)
		must.NoError(t, err, must.Sprint(text))
	}
}
