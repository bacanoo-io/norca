// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"

	client "github.com/bacanoo-io/norca/norca/client/config"
)

func TestConfigSecrets(t *testing.T) {
	ci.Parallel(t)
	file := filepath.Join(t.TempDir(), "agent.hcl")
	secrets := func(content string) []string {
		must.NoError(t, os.WriteFile(file, []byte(content), 0o600))
		c, err := ParseConfigFile(file)
		must.NoError(t, err)
		return configSecrets(c)
	}

	must.Eq(t, []string{
		"client.consul_compat.anonymous_token",
		"client.consul_compat.kv.nats.password",
		"client.consul_compat.kv.nats.token",
		"client.consul_compat.kv.nats.urls",
		"client.dns.token",
		"client.meta.db_password",
		"client.options.registry.password",
		"client.server_join.retry_join",
		"consul.auth",
		"consul.token",
		"http_api_response_headers.X-Auth-Token",
		"plugin.args",
		"plugin.config.nested.api_key",
		"plugin.config.registry",
		"server.admission.webhook.url",
		"server.autoscaler.apm.config.token",
		"server.backup.destination.secret_key",
		"server.backup.destination.session_token",
		"server.encrypt",
		"telemetry.otlp.headers.X-Key",
		"telemetry.otlp.logs.headers.X-Key",
		"telemetry.otlp.metrics.headers.X-Key",
		"telemetry.otlp.traces.headers.X-Key",
		"vault.token",
	}, secrets(`
http_api_response_headers { X-Auth-Token = "x", X-Frame-Options = "DENY" }
consul { token = "x", auth = "user:x" }
vault { token = "x" }
plugin "a" {
  args   = ["-verbose", "-token", "x", "--password=x"]
  config { nested { api_key = "x" }, registry = "https://user:x@example.com", other = "x" }
}
client {
  meta { db_password = "x", rack = "x" }
  options { registry.password = "x", other = "x" }
  dns { token = "x" }
  server_join { retry_join = ["provider=aws tag_key=a tag_value=b secret_access_key=x"] }
  consul_compat {
    anonymous_token = "x"
    kv { nats { token = "x", password = "x", urls = ["user:x@host:4222"] } }
  }
}
server {
  encrypt = "x"
  admission { webhook "a" { url = "https://example.com/?token=x" } }
  autoscaler { apm "a" { driver = "a", config { address = "http://example.com", token = "x" } } }
  backup { destination "a" { access_key = "x", secret_key = "x", session_token = "x" } }
}
telemetry {
  otlp {
    headers { X-Key = "x" }
    logs { headers { X-Key = "x" } }
    metrics { headers { X-Key = "x" } }
    traces { headers { X-Key = "x" } }
  }
}`))

	must.SliceEmpty(t, secrets(`
region = "a"
acl { token_ttl = "30s", token_min_expiration_ttl = "1m" }
consul { address = "127.0.0.1:8500" }
vault { address = "https://vault.example.com:8200/?a=b", key_file = "/etc/key.pem" }
tls { key_file = "/etc/key.pem" }
telemetry { otlp { headers_file = "/etc/headers" } }
plugin "docker" {
  args   = ["-credentials-file=/etc/creds", "-auth"]
  config { auth { config = "/root/.docker/config.json", helper = "ecr-login" }, auth_soft_fail = true, session_timeout = "5m" }
}
client {
  servers = ["10.0.0.1:4647", "[::1]:4647", "example.com"]
  options { docker.auth.config = "/root/config.json", docker.auth.helper = "ecr-login", docker.auth.token = "" }
  meta { owner = "ops@example.com", source = "ssh://git@example.com/a" }
}
server {
  retry_join          = ["provider=aws tag_key=a tag_value=b"]
  root_key_gc_interval = "10m"
  server_join { retry_join = ["provider=gce credentials_file=/etc/creds tag_value=b"] }
}`))
}

// A new setting for a secret must not be forgotten: each one with a name that says so is in
// the list, or known here as harmless.
func TestConfigSecrets_AllSettings(t *testing.T) {
	ci.Parallel(t)
	harmless := []string{
		"acl.token_max_expiration_ttl", "acl.token_min_expiration_ttl", "acl.token_ttl", // times
		"client.secrets.vault_compat.token_ttl", "vault.task_token_ttl",
		"server.acl_token_gc_threshold", "server.root_key_gc_interval", "server.root_key_gc_threshold",
		"server.root_key_rotation_threshold",
		"server.backup.signing.trusted_keys",                                                                                    // public keys
		"server.backup.destination.access_key",                                                                                  // the name of the secret key
		"server.backup.destination.kms_key", "server.backup.destination.encryption.kms_key", "server.backup.encryption.kms_key", // names of keys
	}
	found := map[string]bool{}
	var walk func(path string, typ reflect.Type)
	walk = func(path string, typ reflect.Type) {
		switch typ.Kind() {
		case reflect.Pointer, reflect.Slice:
			walk(path, typ.Elem())
		case reflect.Struct:
			if typ == reflect.TypeFor[norca.Config]() || typ == reflect.TypeFor[client.Config]() {
				return // not of a file
			}
			for i := range typ.NumField() {
				if name, ok := settingName(typ.Field(i)); ok {
					walk(strings.TrimPrefix(path+name, "."), typ.Field(i).Type)
				}
			}
		case reflect.String, reflect.Map, reflect.Interface:
			found[path] = true
		}
	}
	walk("", reflect.TypeFor[Config]())
	for _, key := range append(slices.Clone(secretKeys), harmless...) {
		must.True(t, found[key], must.Sprintf("%s is no setting", key))
	}
	for path := range found {
		name := path[strings.LastIndex(path, ".")+1:]
		if !isSecretName(name) && !strings.Contains(name, "key") && name != "encrypt" && name != "headers" || isFileName(name) {
			continue
		}
		if !slices.Contains(secretKeys, path) && !slices.Contains(harmless, path) {
			t.Errorf("is %s a secret?", path)
		}
	}
}

func TestExposedSecrets(t *testing.T) {
	ci.Parallel(t)
	if runtime.GOOS == "windows" {
		t.Skip("the mode of a file does not tell who can read it")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	must.NoError(t, err)
	must.NoError(t, os.Chmod(filepath.Dir(dir), 0o755)) // that of the test, made for its owner
	must.NoError(t, os.Chmod(dir, 0o755))
	write := func(name, content string, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		must.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		must.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		must.NoError(t, os.Chmod(path, mode))
		return path
	}
	const secret = `consul { token = "very-secret", auth = "user:very-secret" }`
	shared := func(d string) bool { return d == dir || d == filepath.Join(dir, "closed") }

	open := write("open.hcl", secret, 0o644)
	link := filepath.Join(dir, "own", "link.hcl")
	files := []string{
		open,
		write("closed.hcl", secret, 0o640),
		write("harmless.hcl", `region = "a"`, 0o644),
		write("own/open.hcl", secret, 0o644), // hidden from tasks
		write("closed/open.hcl", secret, 0o644),
		filepath.Join(dir, "gone.hcl"),
	}
	must.NoError(t, os.Chmod(filepath.Join(dir, "closed"), 0o750))
	msgs := exposedSecrets(files, shared)
	must.Len(t, 1, msgs)
	for _, part := range []string{open, "consul.auth, consul.token", "chmod o-r"} {
		must.StrContains(t, msgs[0], part)
	}
	must.StrNotContains(t, msgs[0], "very-secret")

	// What counts is the file, and not a link to it.
	must.NoError(t, os.Symlink("../open.hcl", link))
	msgs = exposedSecrets([]string{link}, shared)
	must.Len(t, 1, msgs)
	must.StrContains(t, msgs[0], open)
}

// The client gets all paths that the agent has its configuration from.
func TestConfig_AgentConfigPaths(t *testing.T) {
	ci.Parallel(t)
	dir := t.TempDir()
	must.NoError(t, os.Mkdir(filepath.Join(dir, "conf"), 0o755))
	must.NoError(t, os.Mkdir(filepath.Join(dir, "empty"), 0o755))
	one, two := filepath.Join(dir, "one.hcl"), filepath.Join(dir, "conf", "two.hcl")
	must.NoError(t, os.WriteFile(one, []byte(`region = "a"`), 0o600))
	must.NoError(t, os.WriteFile(two, []byte(`datacenter = "a"`), 0o600))

	paths := func(args ...string) []string {
		cmd := &Command{Ui: cli.NewMockUi(), args: append(args, "-client", "-data-dir="+dir)}
		config := cmd.readConfig()
		must.NotNil(t, config)
		conf, err := convertClientConfig(config.Copy())
		must.NoError(t, err)
		return conf.AgentConfigPaths
	}
	must.SliceEmpty(t, paths())
	must.Eq(t, []string{one, filepath.Join(dir, "conf"), filepath.Join(dir, "empty"), one, two},
		paths("-config", one, "-config", filepath.Join(dir, "conf"), "-config", filepath.Join(dir, "empty")))

	// The agent can be started with a path from its directory.
	wd, err := os.Getwd()
	must.NoError(t, err)
	if rel, err := filepath.Rel(wd, one); err == nil {
		must.Eq(t, []string{one, one}, paths("-config", rel))
	}
}
