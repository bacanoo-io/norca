// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package resourcespec

import (
	"encoding/json"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/shoenig/test/must"
)

func TestParseNamespaceAndQuota(t *testing.T) {
	ns, err := ParseNamespace([]byte(`
name        = "team"
description = "Team namespace"
quota       = "team-quota"
meta { environment = "production" }
`))
	must.NoError(t, err)
	must.Eq(t, "team", ns.Name)
	must.Eq(t, "team-quota", ns.Quota)
	must.Eq(t, "production", ns.Meta["environment"])

	q, err := ParseQuota([]byte(`
name = "team-quota"
limit {
  region = "global"
  region_limit { cpu = 2000 memory = 1024 }
}
`))
	must.NoError(t, err)
	must.Eq(t, "team-quota", q.Name)
	must.Eq(t, 2000, *q.Limits[0].RegionLimit.CPU)
}

// A typing mistake in a namespace file is an error with the name of the key:
// without it the namespace would lack a restriction, and nobody would know.
func TestParseNamespace_Mistakes(t *testing.T) {
	block := func(name, attribute string) string { return name + " {\n  " + attribute + "\n}\n" }
	for source, message := range map[string]string{
		`qouta = "small"`: "invalid key: qouta",
		block("capabilites", `disabled_task_drivers = ["raw_exec"]`):  "invalid key: capabilites",
		block("capabilities", `disable_task_drivers = ["raw_exec"]`):  "invalid key: disable_task_drivers",
		block("node_pool_config", `alowed = ["a"]`):                   "invalid key: alowed",
		block(`capabilities "x"`, `disabled_task_drivers = ["exec"]`): "takes no label",
		`capabilities = ["raw_exec"]`:                                 "capabilities is not a block",
		block("meta", "a = 1\n  a = 2"):                               "meta: a is written twice",
		block("capabilities", `enabled_task_drivers = ["a"]`) +
			block("capabilities", `disabled_task_drivers = ["b"]`): `only one "capabilities" block allowed`,
	} {
		_, err := ParseNamespace([]byte("name = \"n\"\n" + source))
		must.ErrorContains(t, err, message, must.Sprint(source))
	}

	ns, err := ParseNamespace([]byte(`
name        = "n"
description = "d"
quota       = "q"
meta {
  code = 0123
}
capabilities {
  enabled_task_drivers  = ["docker"]
  disabled_task_drivers = ["raw_exec"]
}
node_pool_config {
  default = "a"
  allowed = ["a", "b"]
}
`))
	must.NoError(t, err)
	must.Eq(t, &api.Namespace{
		Name: "n", Description: "d", Quota: "q", Meta: map[string]string{"code": "0123"},
		Capabilities:          &api.NamespaceCapabilities{EnabledTaskDrivers: []string{"docker"}, DisabledTaskDrivers: []string{"raw_exec"}},
		NodePoolConfiguration: &api.NamespaceNodePoolConfiguration{Default: "a", Allowed: []string{"a", "b"}},
	}, ns)
}

// The items of a variable file are stored as they are written, with or without
// quotes, and none is dropped for another of the same name.
func TestParseVariable_ItemsAsWritten(t *testing.T) {
	v, err := ParseVariable([]byte(`
path = "p"
items {
  pin     = 0123
  version = 1.10
  size    = 1e3
  enabled = true
  text    = "a\nb"
}
items = {
  more = 0x10
}
`))
	must.NoError(t, err)
	must.Eq(t, api.VariableItems{"pin": "0123", "version": "1.10", "size": "1e3", "enabled": "true", "text": "a\nb", "more": "0x10"}, v.Items)

	for source, message := range map[string]string{
		"items {\n  a = \"1\"\n  a = \"2\"\n}":         "items: a is written twice",
		"items {\n  a = \"1\"\n}\nitems {\n  a = 2\n}": "items: a is written twice",
		"items {\n  a = [\"1\"]\n}":                    "items.a is not a string",
		"items = \"a\"":                                "items is not a block",
	} {
		_, err := ParseVariable([]byte("path = \"p\"\n" + source))
		must.ErrorContains(t, err, message, must.Sprint(source))
	}
}

func TestParseVariableWithSecrets(t *testing.T) {
	v, secrets, err := ParseVariableWithSecrets([]byte(`
path = "config/redis"
items { user = "admin" }
secret_items = ["password"]
`))
	must.NoError(t, err)
	must.Eq(t, "config/redis", v.Path)
	must.Eq(t, map[string]string{"user": "admin"}, v.Items)
	must.Eq(t, []string{"password"}, secrets)

	_, _, err = ParseVariableWithSecrets([]byte(`
path = "x"
items { password = "plain" }
secret_items = ["password"]
`))
	must.ErrorContains(t, err, "must not have a value")
}

func TestParseACLPolicy(t *testing.T) {
	p, err := ParseACLPolicy("read.acl.hcl", []byte(`
policy "redis-read" {
  description = "read"
  rules = <<EOT
namespace "default" { policy = "read" }
EOT
  job_acl {
    job_id = "redis"
  }
}
`))
	must.NoError(t, err)
	must.Eq(t, "redis-read", p.Name)
	must.StrContains(t, p.Rules, `policy = "read"`)
	must.Eq(t, "redis", p.JobACL.JobID)
}

func TestParseAdmissionPolicyAndObjects(t *testing.T) {
	ap, err := ParseAdmissionPolicy("p.admission.hcl", []byte(`
name = "signed"
match {
  namespaces = ["prod"]
  resources  = ["release"]
}
trusted_keys = ["-----BEGIN PUBLIC KEY-----\nabc\n-----END PUBLIC KEY-----\n"]
`))
	must.NoError(t, err)
	must.Eq(t, []string{"release"}, ap.Match.Resources)
	must.Len(t, 1, ap.TrustedKeys)

	k, err := ParseObjectKind("w.kind.hcl", []byte(`
kind "Widget" {
  group  = "example.com"
  schema = jsonencode({ type = "object" })
}
`), false)
	must.NoError(t, err)
	must.Eq(t, "example.com/Widget", k.KindRef())
	must.True(t, k.Namespaced)

	o, err := ParseCustomObject("w.object.hcl", []byte(`
kind = "example.com/Widget"
name = "w1"
spec { size = 2 }
`), false)
	must.NoError(t, err)
	must.Eq(t, "w1", o.Name)
	must.Eq[any](t, json.Number("2"), o.Spec["size"])
}

// The integers of an object file keep all their digits.
func TestParseCustomObject_Numbers(t *testing.T) {
	for name, content := range map[string]string{
		"o.hcl":  "kind = \"g.example.com/K\"\nname = \"o\"\nspec {\n id = 9007199254740993\n list = [-9007199254740993, 1.50]\n b { large = 18446744073709551615 }\n}",
		"o.json": `{"Group":"g.example.com","Kind":"K","Name":"o","Spec":{"id":9007199254740993,"list":[-9007199254740993,1.50],"b":{"large":18446744073709551615}}}`,
	} {
		o, err := ParseCustomObject(name, []byte(content), false)
		must.NoError(t, err)
		must.Eq(t, map[string]any{
			"id":   json.Number("9007199254740993"),
			"list": []any{json.Number("-9007199254740993"), json.Number("1.5")},
			"b":    map[string]any{"large": json.Number("18446744073709551615")},
		}, o.Spec, must.Sprint(name))
	}
	_, err := ParseCustomObject("o.hcl", []byte("kind = \"g/K\"\nname = \"o\"\nspec { a = 1e999 }"), false)
	must.ErrorContains(t, err, "out of range")
}
