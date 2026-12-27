// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi_test

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/hashicorp/hcl/v2"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"
	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// An object kind of a module is decoded by the parser of Norca: named by
// its name attribute, columns and webhooks in their order, rules from rule
// blocks.
func TestResourceDecoder_ObjectKind(t *testing.T) {
	t.Parallel()

	eng, err := rigger.New(rigger.WithJobDecoder(norcaapi.JobDecoder{}), rigger.WithResourceDecoder(norcaapi.ResourceDecoder{}))
	if err != nil {
		t.Fatal(err)
	}

	m, diags := eng.LoadModule(t.Context(), fstest.MapFS{
		metadataFile: {Data: []byte("module {\n  name    = \"app\"\n  version = \"1.0.0\"\n}\n")},
		"record.kind.hcl": {Data: []byte(`kind "record" {
  name        = "Record"
  group       = "example.com"
  description = "A record"
  schema      = "{}"

  rule {
    expression = "has(self.spec)"
    message    = "a spec"
  }

  columns {
    column "Zone" { path = "spec.zone" }
    column "Name" { path = "spec.name" }
  }

  dynamic "webhook" {
    for_each = ["validate", "default"]
    labels   = [webhook.value]

    content {
      mode = webhook.value
      url  = "https://hooks.example.com/${webhook.value}"
    }
  }
}
`)},
	})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	kind := decodedKind(t, eng, m)

	if kind.Kind != "Record" || kind.Group != "example.com" || !kind.Namespaced || len(kind.Rules) != 1 {
		t.Errorf("kind = %+v", kind)
	}

	checkOrder(t, kind)
}

// decodedKind evaluates m and decodes its one resource, an object kind.
func decodedKind(t *testing.T, eng *rigger.Engine, m *rigger.Module) *api.ObjectKind {
	t.Helper()

	res, diags := eng.Evaluate(t.Context(), m, install)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if len(res.Resources) != 1 || res.Resources[0].Kind != resource.KindObjectKind {
		t.Fatalf("resources = %+v", res.Resources)
	}

	var kind api.ObjectKind
	if err := json.Unmarshal(res.Resources[0].Spec, &kind); err != nil {
		t.Fatal(err)
	}

	return &kind
}

// checkOrder checks the columns and webhooks of the kind of the test.
func checkOrder(t *testing.T, kind *api.ObjectKind) {
	t.Helper()

	if len(kind.Columns) != 2 || kind.Columns[0].Name != "Zone" || kind.Columns[1].Name != "Name" {
		t.Errorf("columns = %+v", kind.Columns)
	}

	if len(kind.Webhooks) != 2 || kind.Webhooks[0].Name != "validate" || kind.Webhooks[1].URL != "https://hooks.example.com/default" {
		t.Errorf("webhooks = %+v", kind.Webhooks)
	}
}

// mapped evaluates a module of one resource with the decoders and the kinds
// of Norca, and maps it onto the resource of a release request, as a plan
// and an apply do. Of the namespace of the release: install.Namespace.
func mapped(t *testing.T, file, src string) (*api.ReleaseResource, hcl.Diagnostics) {
	t.Helper()

	res, diags := evaluated(t, file, src)
	if diags.HasErrors() {
		return nil, diags
	}

	if len(res.Resources) != 1 {
		t.Fatalf("resources = %+v", res.Resources)
	}

	r := res.Resources[0]

	req, err := norcaapi.ApplyRequest(host.ApplyRequest{
		Release:   host.ReleaseRef{Namespace: install.Namespace, Name: install.Release},
		Resources: []resource.Resource{{Kind: r.Kind, Name: r.Name, Spec: r.Spec, Hook: r.Hook}},
	})
	if err != nil {
		return nil, hcl.Diagnostics{{Severity: hcl.DiagError, Summary: "Not mapped", Detail: err.Error()}}
	}

	return req.Resources[0], nil
}

// evaluated evaluates a module of one resource with the decoders and the
// kinds of Norca, as module validate, render and test do.
func evaluated(t *testing.T, file, src string) (*rigger.Result, hcl.Diagnostics) {
	t.Helper()

	eng, err := rigger.New(
		rigger.WithLogger(slog.New(slog.DiscardHandler)),
		rigger.WithJobDecoder(norcaapi.JobDecoder{}),
		rigger.WithResourceDecoder(norcaapi.ResourceDecoder{}),
		rigger.WithKinds(norcaapi.Kinds()...),
	)
	if err != nil {
		t.Fatal(err)
	}

	m, diags := eng.LoadModule(t.Context(), fstest.MapFS{
		metadataFile: {Data: []byte("module {\n  name    = \"app\"\n  version = \"1.0.0\"\n}\n")},
		file:         {Data: []byte(src)},
	})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	return eng.Evaluate(t.Context(), m, install)
}

// A quota of a module is in the format of Norca's quota file, as norca
// quota init writes it: a limit block with its region_limit, the task
// defaults and maximums (review R21).
func TestResourceDecoder_Quota(t *testing.T) {
	t.Parallel()

	r, diags := mapped(t, "default-quota.quota.hcl", `quota "default-quota" {
  description = "Limit the shared default namespace"

  limit {
    region = rigger.region

    region_limit {
      cpu        = 2500
      memory     = 1000
      memory_max = 1000
    }

    variables_limit = 1000
    allocations     = 100
  }

  task_defaults {
    cpu    = 100
    memory = 256
  }

  task_max {
    cpu    = 1000
    memory = 1000
  }

  enforce = "schedule"
}
`)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	n := func(v int) *int { return &v }
	want := &api.QuotaSpec{
		Name: "default-quota", Description: "Limit the shared default namespace", Enforce: "schedule",
		Limits: []*api.QuotaLimit{{
			Region:         install.Region,
			RegionLimit:    &api.Resources{CPU: n(2500), MemoryMB: n(1000), MemoryMaxMB: n(1000)},
			VariablesLimit: n(1000), Allocations: n(100),
		}},
		TaskDefaults: &api.Resources{CPU: n(100), MemoryMB: n(256)},
		TaskMax:      &api.Resources{CPU: n(1000), MemoryMB: n(1000)},
	}

	if got, expected := jsonOf(t, r.Quota), jsonOf(t, want); got != expected {
		t.Errorf("quota = %s\nwant %s", got, expected)
	}
}

// jsonOf is v as JSON, to compare.
func jsonOf(t *testing.T, v any) string {
	t.Helper()

	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

// A quota with an attribute Norca's quota file does not have fails its
// evaluation, so module validate refuses what an apply would (review R4).
func TestResourceDecoder_QuotaUnknownAttribute(t *testing.T) {
	t.Parallel()

	_, diags := evaluated(t, "q.quota.hcl", "quota \"q\" {\n  no_such_field = true\n}\n")
	if !diags.HasErrors() || !strings.Contains(diags.Error(), "no_such_field") {
		t.Errorf("diagnostics = %v, want the attribute no_such_field refused", diags)
	}
}

// Norca's file of a quota is read by its HCL 1 parser, which takes "${" and
// "%{" in a string as they are: a text of the module that holds them is
// refused, not changed on the way.
func TestResourceDecoder_QuotaTemplateSequence(t *testing.T) {
	t.Parallel()

	for _, text := range []string{"$${x}", "%%{x}"} {
		_, diags := mapped(t, "q.quota.hcl", "quota \"q\" {\n  description = \"costs "+text+"\"\n}\n")
		if !diags.HasErrors() || !strings.Contains(diags.Error(), text[1:3]) {
			t.Errorf("%s: diagnostics = %v, want the text refused", text, diags)
		}
	}
}

// An external service of a module is in the format of norca service apply:
// its attributes in the block, its checks as check blocks, named by its
// label unless a name attribute names it (review R21).
func TestResourceDecoder_ExternalService(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, src, expected string
	}{
		{
			name: "named by the label",
			src: `external "db" {
  address = "10.0.0.5"
  port    = 5432
  tags    = ["pg"]

  check {
    type     = "tcp"
    tcp      = "10.0.0.5:5432"
    interval = "10s"
    timeout  = "2s"
  }
}
`,
			expected: "db",
		},
		{
			name:     "named by name",
			src:      "external \"db\" {\n  name    = \"pg-${rigger.release}\"\n  address = \"10.0.0.5\"\n  port    = 5432\n}\n",
			expected: "pg-" + install.Release,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			r, diags := mapped(t, "db.external.hcl", tt.src)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			checkExternal(t, r.ExternalService, tt.expected, strings.Contains(tt.src, "check"))
		})
	}
}

// checkExternal checks the external service of the tests: its name, its
// address and port in the namespace of the release, not declared, and its
// check of TCP when it has one.
func checkExternal(t *testing.T, e *api.ExternalServiceItem, name string, withCheck bool) {
	t.Helper()

	if e == nil || e.Service == nil || e.Service.Name != name || e.Service.Address != "10.0.0.5" || e.Service.Port != 5432 {
		t.Fatalf("external service = %+v", e)
	}

	if e.Namespace != install.Namespace || e.Service.Declared {
		t.Errorf("namespace %q, declared %v; want the namespace of the release, not declared", e.Namespace, e.Service.Declared)
	}

	checks := e.Service.Checks
	if withCheck && (len(checks) != 1 || checks[0].Type != "tcp" || checks[0].Interval != 10*time.Second) {
		t.Errorf("checks = %+v", checks)
	}
}

// An object keeps the digits of its integers, and a field that the API type
// does not have is refused.
func TestReleaseResource_Object(t *testing.T) {
	t.Parallel()

	res, diags := mapped(t, "o.object.hcl", `object "o" {
  kind = "g.example.com/K"
  spec {
    id   = 9007199254740993
    list = [18446744073709551615, 2]
  }
}
`)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	spec, err := json.Marshal(res.Object.Spec)
	if err != nil {
		t.Fatal(err)
	}

	if got, want := string(spec), `{"id":9007199254740993,"list":[18446744073709551615,2]}`; got != want {
		t.Errorf("spec = %s, want %s", got, want)
	}

	_, err = norcaapi.ApplyRequest(host.ApplyRequest{
		Release: host.ReleaseRef{Namespace: install.Namespace, Name: install.Release},
		Resources: []resource.Resource{{
			Kind: resource.KindObject, Name: "o",
			Spec: json.RawMessage(`{"Group":"g.example.com","Kind":"K","Name":"o","Sepc":{"id":1}}`),
		}},
	})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "sepc") {
		t.Errorf("an unknown field gave the error %v", err)
	}
}

// The kinds that keep the value of their block read the format of Norca's
// own files too: a namespace as norca namespace apply reads it (review
// R21).
func TestReleaseResource_NamespaceFormat(t *testing.T) {
	t.Parallel()

	ns, diags := mapped(t, "prod.namespace.hcl", `namespace "prod" {
  description = "Production API servers"
  quota       = "prod-api"

  meta {
    owner = "api"
  }

  capabilities {
    enabled_task_drivers  = ["docker", "exec"]
    disabled_task_drivers = ["raw_exec"]
  }

  node_pool_config {
    default = "prod"
    allowed = ["prod", "shared"]
  }
}
`)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	n := ns.Namespace
	if n.Name != "prod" || n.Quota != "prod-api" || n.Meta["owner"] != "api" || len(n.Capabilities.DisabledTaskDrivers) != 1 ||
		n.NodePoolConfiguration.Default != "prod" || len(n.NodePoolConfiguration.Allowed) != 2 {
		t.Errorf("namespace = %+v", n)
	}
}

// So does an admission policy, as norca admission apply reads it (review
// R21).
func TestReleaseResource_AdmissionFormat(t *testing.T) {
	t.Parallel()

	adm, diags := mapped(t, "images.admission.hcl", `admission "images" {
  action = "deny"

  match {
    namespaces = ["*"]
    resources  = ["job"]
  }

  rule {
    expression = "true"
    message    = "always"
  }
}
`)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if p := adm.AdmissionPolicy; p.Name != "images" || p.Action != "deny" || len(p.Match.Namespaces) != 1 || len(p.Rules) != 1 || p.Rules[0].Message != "always" {
		t.Errorf("admission policy = %+v", p)
	}
}

// A block under a condition is a dynamic block of one item (design 4.3): a
// list of one where the kind has one block (review R21).
func TestReleaseResource_DynamicBlockOfOne(t *testing.T) {
	t.Parallel()

	r, diags := mapped(t, "web.acl.hcl", `policy "web" {
  rules = ""

  dynamic "job_acl" {
    for_each = [rigger.release]

    content {
      job_id = job_acl.value
    }
  }
}
`)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if j := r.ACLPolicy.JobACL; j == nil || j.JobID != install.Release || j.Namespace != install.Namespace {
		t.Errorf("job_acl = %+v, want the job %s of %s", j, install.Release, install.Namespace)
	}
}
