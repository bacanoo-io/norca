// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"
	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/runref"
)

// spec parses src, the job file of a module, and returns its job block
// with an evaluation context in the way of Rigger: the values of var, the
// release in rigger, and runtime references given back as their text.
func spec(t *testing.T, src string) host.JobSpec {
	t.Helper()

	file, diags := hclsyntax.ParseConfig([]byte(src), "web.norca.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	content, diags := file.Body.Content(&hcl.BodySchema{
		Blocks: []hcl.BlockHeaderSchema{{Type: "job", LabelNames: []string{"name"}}},
	})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	return host.JobSpec{
		Block: content.Blocks[0],
		EvalContext: &hcl.EvalContext{
			Variables: map[string]cty.Value{
				"var":    cty.ObjectVal(map[string]cty.Value{"count": cty.NumberIntVal(2)}),
				"rigger": cty.ObjectVal(map[string]cty.Value{releaseKey: cty.StringVal("shop")}),
			},
			UndefinedVariable: func(tr hcl.Traversal) (cty.Value, hcl.Diagnostics) {
				r := tr.SourceRange()

				return cty.StringVal("${" + src[r.Start.Byte:r.End.Byte] + "}"), nil
			},
		},
	}
}

const webJob = `job "web" {
  name = rigger.release

  group "web" {
    count = var.count

    task "web" {
      driver = "docker"

      config {
        image = "ghcr.io/example/web:1.4.2"
      }

      env {
        NODE = "${node.class}"
      }
    }
  }
}
`

func TestJobDecoder_DecodeJob(t *testing.T) {
	t.Parallel()

	job, diags := norcaapi.JobDecoder{}.DecodeJob(t.Context(), spec(t, webJob))
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if job.ID != "web" {
		t.Errorf("ID = %q, want web", job.ID)
	}

	var decoded api.Job
	if err := json.Unmarshal(job.Spec, &decoded); err != nil {
		t.Fatalf("Spec is not the JSON of an API job: %v", err)
	}

	if *decoded.Name != "shop" {
		t.Errorf("name = %q, want the release shop", *decoded.Name)
	}

	group := decoded.TaskGroups[0]
	if *group.Count != 2 {
		t.Errorf("count = %d, want 2", *group.Count)
	}

	if env := group.Tasks[0].Env["NODE"]; env != "${node.class}" {
		t.Errorf("env NODE = %q, want the runtime reference passed through", env)
	}
}

func TestJobDecoder_DecodeJobErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		isCancelled bool
		spec        host.JobSpec
		expected    string
	}{
		{
			name:     "wrong type",
			spec:     spec(t, strings.Replace(webJob, "count = var.count", `count = "two"`, 1)),
			expected: "web.norca.hcl:5,",
		},
		{
			name:        "cancelled",
			isCancelled: true,
			spec:        spec(t, webJob),
			expected:    "The decoding was cancelled",
		},
		{
			name:     "no block",
			spec:     host.JobSpec{},
			expected: "No job block",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			if tt.isCancelled {
				cancel()
			}

			_, diags := norcaapi.JobDecoder{}.DecodeJob(ctx, tt.spec)
			if !diags.HasErrors() {
				t.Fatal("DecodeJob() gave no error")
			}

			if !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), tt.expected)
			}
		})
	}
}

// lookupModule is a module of one job "app" with the variables variables,
// the attributes jobAttrs of the job and a task "app" with the content
// task, for the tests of the service lookups of a job attribute.
func lookupModule(variables, jobAttrs, task string) fstest.MapFS {
	return fstest.MapFS{
		metadataFile:  {Data: []byte("module {\n  name    = \"app\"\n  version = \"1.0.0\"\n}\n")},
		variablesFile: {Data: []byte(variables)},
		appFile: {Data: []byte("job \"app\" {\n" + jobAttrs + "\n  group \"app\" {\n    task \"app\" {\n      driver = \"docker\"\n\n" +
			task + "\n    }\n  }\n}\n")},
	}
}

// serviceRef declares var.redis, a service reference of region.
func serviceRef(region string) string {
	return `variable "redis" {
  type    = object({ service = string, namespace = string, region = string, min = number,
                     datacenters = list(string), shared = bool })
  default = { service = "cache-sentinel", namespace = "shop", region = "` + region + `", min = 2,
              datacenters = ["dc-1"], shared = false }
}
`
}

// lookupTask evaluates the module of lookupModule and returns its task.
func lookupTask(t *testing.T, variables, jobAttrs, task string) *api.Task {
	t.Helper()

	res, diags := evaluate(t, lookupModule(variables, jobAttrs, task))
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	return firstJob(t, res).TaskGroups[0].Tasks[0]
}

// canonicalLookups returns the lookups as a task holds them once added,
// and their labels.
func canonicalLookups(lookups ...*api.ServiceLookup) ([]*api.ServiceLookup, []string) {
	task := &api.Task{}
	labels := make([]string, 0, len(lookups))

	for _, l := range lookups {
		labels = append(labels, task.AddServiceLookup(l))
	}

	return task.ServiceLookups, labels
}

// withLabels replaces {0}, {1}... in s with the labels.
func withLabels(s string, labels []string) string {
	for i, l := range labels {
		s = strings.ReplaceAll(s, "{"+strconv.Itoa(i)+"}", l)
	}

	return s
}

// checkLookups checks that task has the lookups, in their order.
func checkLookups(t *testing.T, task *api.Task, want []*api.ServiceLookup) {
	t.Helper()

	if !reflect.DeepEqual(task.ServiceLookups, want) {
		got, _ := json.Marshal(task.ServiceLookups)
		expected, _ := json.Marshal(want)
		t.Errorf("lookups = %s, want %s", got, expected)
	}
}

// Names the tests of the package repeat: a service, a datacenter, a job, a
// namespace, a key of the variable rigger, and the range of a lookup the
// gate reads.
const (
	apiService    = "api"
	dc1           = "dc-1"
	appName       = "app"
	appsNamespace = "apps"
	releaseKey    = "release"
	rangeAPI      = `range nomadService "api"`
)

// cfgEnv is the variable of the environment of the tests that holds an
// encoded configuration.
const cfgEnv = "CFG"

// addresses0 is the reference to the addresses of the first lookup, its
// label written {0} (withLabels).
const addresses0 = "${service.{0}.addresses}"

// joinFirst is the error of addresses a job attribute takes as list items.
const joinFirst = `service_addresses(): in a job attribute the addresses are one string; join them first, ` +
	`e.g. join(",", service_addresses(...))`

// service_addresses() joined in an env becomes a service lookup of the task
// and the reference to its addresses (design service-lookups 6); a runtime
// environment variable beside it keeps ${NAME}.
func TestEncodeJob_ServiceLookupInEnv(t *testing.T) {
	t.Parallel()

	task := lookupTask(t, "", "", `env {
        A   = join(",", service_addresses("cache-sentinel", { min = 3 }))
        DIR = runtime_env("NORCA_ALLOC_DIR")
      }`)

	want, labels := canonicalLookups(&api.ServiceLookup{Service: "cache-sentinel", Min: new(3), Separator: new(",")})
	checkLookups(t, task, want)

	if !regexp.MustCompile(`^svc-[0-9a-f]{6}$`).MatchString(labels[0]) {
		t.Errorf("label = %q, want svc- and 6 hex characters", labels[0])
	}

	if a := task.Env["A"]; a != "${service."+labels[0]+".addresses}" {
		t.Errorf("env A = %q, want the reference to the addresses of %s", a, labels[0])
	}

	if dir := task.Env["DIR"]; dir != "${NORCA_ALLOC_DIR}" {
		t.Errorf("env DIR = %q, want ${NORCA_ALLOC_DIR}", dir)
	}
}

// service_addresses() as an item of the args is one argument of all the
// addresses.
func TestEncodeJob_ServiceLookupInArgs(t *testing.T) {
	t.Parallel()

	task := lookupTask(t, "", "", `config {
        image = "busybox"
        args  = ["--peers", service_addresses("p", { exclude_self = true })]
      }`)

	want, labels := canonicalLookups(&api.ServiceLookup{Service: "p", ExcludeSelf: true})
	checkLookups(t, task, want)

	args, _ := task.Config["args"].([]any)
	if expected := []any{"--peers", "${service." + labels[0] + ".addresses}"}; !reflect.DeepEqual(args, expected) {
		t.Errorf("args = %#v, want %#v", task.Config["args"], expected)
	}
}

// lookupPlaceCase is a case of the places of a job attribute: the lookups
// the task makes, and the env and config it is written as.
type lookupPlaceCase struct {
	name      string
	variables string
	jobAttrs  string
	task      string
	lookups   []*api.ServiceLookup
	env       map[string]string // {0}, {1}... are the labels
	config    string            // the JSON of the config, with the labels
}

// lookupPlaceCases are the cases of the places of a job attribute a lookup
// is written from.
func lookupPlaceCases() []lookupPlaceCase {
	return []lookupPlaceCase{
		{
			name:    "a separator jsonencode escapes",
			task:    `env { CFG = jsonencode({ peers = join("\t", service_addresses("x")) }) }`,
			lookups: []*api.ServiceLookup{{Service: "x", Separator: new(`\t`)}},
			env:     map[string]string{cfgEnv: `{"peers":"${service.{0}.addresses}"}`},
		},
		{
			name:    "a separator two encoders escape",
			task:    `env { CFG = jsonencode({ inner = jsonencode({ peers = join("\"", service_addresses("x")) }) }) }`,
			lookups: []*api.ServiceLookup{{Service: "x", Separator: new(`\\\"`)}},
			env:     map[string]string{cfgEnv: `{"inner":"{\"peers\":\"${service.{0}.addresses}\"}"}`},
		},
		{
			name:    "joined addresses inside a string of yamlencode",
			task:    `env { CFG = yamlencode({ url = "redis://${join(",", service_addresses("x"))}/0" }) }`,
			lookups: []*api.ServiceLookup{{Service: "x", Separator: new(",")}},
			env:     map[string]string{cfgEnv: "url: \"redis://${service.{0}.addresses}/0\"\n"},
		},
		{
			name:    "an address in an encoder",
			task:    `env { CFG = jsonencode({ addr = service_address("db", { port = false }) }) }`,
			lookups: []*api.ServiceLookup{{Service: "db", Port: new(false)}},
			env:     map[string]string{cfgEnv: `{"addr":"${service.{0}.address}"}`},
		},
		{
			name: "a min of one is the default",
			task: `env {
        A = join(",", service_addresses("x"))
        B = join(",", service_addresses("x", { min = 1 }))
      }`,
			lookups: []*api.ServiceLookup{{Service: "x", Separator: new(",")}},
			env:     map[string]string{"A": addresses0, "B": addresses0},
		},
		{
			name:    "wait = true, which a job attribute always does",
			task:    `env { A = join(",", service_addresses("x", { wait = true })) }`,
			lookups: []*api.ServiceLookup{{Service: "x", Separator: new(",")}},
			env:     map[string]string{"A": addresses0},
		},
		{
			name: "every option",
			task: `env {
        A = join(" ", service_addresses("x", { namespace = "other", datacenters = ["dc-1"], tag = "v2", timeout = "1m", scheme = "redis" }))
      }`,
			lookups: []*api.ServiceLookup{{
				Service: "x", Namespace: "other", Datacenters: []string{dc1}, Tag: "v2", Timeout: new(time.Minute),
				Scheme: "redis", Separator: new(" "),
			}},
			env: map[string]string{"A": addresses0},
		},
		{
			name:      "a service reference of the region of the release",
			variables: serviceRef("eu"),
			task:      `env { A = join(",", service_addresses(var.redis)) }`,
			lookups: []*api.ServiceLookup{{
				Service: "cache-sentinel", Namespace: lookupNamespace, Datacenters: []string{dc1}, Min: new(2), Separator: new(","),
			}},
			env: map[string]string{"A": addresses0},
		},
		{
			name:      "a service reference of the region of the job",
			variables: serviceRef("us"),
			jobAttrs:  `  region = "us"`,
			task:      `env { A = service_address(var.redis, { min = 1 }) }`,
			lookups:   []*api.ServiceLookup{{Service: "cache-sentinel", Namespace: lookupNamespace, Datacenters: []string{dc1}}},
			env:       map[string]string{"A": "${service.{0}.address}"},
		},
		{
			name: "the config, in order of its keys",
			task: `config {
        image = "busybox"
        peers = service_addresses("p")

        labels {
          b = join(",", service_addresses("b"))
          a = join(",", service_addresses("a"))
        }
      }`,
			lookups: []*api.ServiceLookup{
				{Service: "a", Separator: new(",")}, {Service: "b", Separator: new(",")}, {Service: "p"},
			},
			config: `{"image":"busybox","labels":[{"a":"${service.{0}.addresses}","b":"${service.{1}.addresses}"}],` +
				`"peers":["${service.{2}.addresses}"]}`,
		},
	}
}

// The places of a job attribute a lookup is written from, and what a part
// becomes there: in an encoded configuration quoted as the encoder quotes,
// with the separator escaped as the encoder escapes it (the client writes
// it as it is into the quoted text).
func TestEncodeJob_ServiceLookupPlaces(t *testing.T) {
	t.Parallel()

	tests := lookupPlaceCases()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			task := lookupTask(t, tt.variables, tt.jobAttrs, tt.task)

			want, labels := canonicalLookups(tt.lookups...)
			checkLookups(t, task, want)

			for k, v := range tt.env {
				if got, expected := task.Env[k], withLabels(v, labels); got != expected {
					t.Errorf("env %s = %q, want %q", k, got, expected)
				}
			}

			if tt.config == "" {
				return
			}

			got, err := json.Marshal(task.Config)
			if err != nil {
				t.Fatal(err)
			}

			if expected := withLabels(tt.config, labels); string(got) != expected {
				t.Errorf("config = %s, want %s", got, expected)
			}
		})
	}
}

// The lookups are written in an order of their own, not of a map: the job
// of a module is the same each time it is rendered (a plan shows no change).
func TestEncodeJob_ServiceLookupStableAcrossRenders(t *testing.T) {
	t.Parallel()

	fsys := lookupModule("", "", `env {
        A = join(",", service_addresses("a"))
        B = join(",", service_addresses("b"))
        C = join(",", service_addresses("c"))
        D = join(",", service_addresses("d"))
        E = join(",", service_addresses("e"))
        F = join(",", service_addresses("f"))
      }

      config {
        image = "busybox"
        args  = ["--g", service_addresses("g"), "--h", service_addresses("h")]
        z     = join(",", service_addresses("z"))
        y     = join(",", service_addresses("y"))
      }`)

	var first []byte

	for i := range 10 {
		res, diags := evaluate(t, fsys)
		if diags.HasErrors() {
			t.Fatal(diags)
		}

		spec := res.Resources[0].Spec
		if i == 0 {
			first = spec

			continue
		}

		if !bytes.Equal(spec, first) {
			t.Fatalf("render %d is\n%s\nthe first\n%s", i, spec, first)
		}
	}
}

// A service part where the client resolves no service lookup is an error
// that names the place.
func TestEncodeJob_ServicePartInGroupService(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		metadataFile: {Data: []byte("module {\n  name    = \"app\"\n  version = \"1.0.0\"\n}\n")},
		appFile: {Data: []byte(`job "app" {
  group "app" {
    service {
      name = "web"
      tags = [join(",", service_addresses("db"))]
    }

    task "app" {
      driver = "docker"
    }
  }
}
`)},
	}

	_, diags := evaluate(t, fsys)

	const want = "service_addresses(): can be used only in a task's env, args and config, or a task template"
	if !strings.Contains(diags.Error(), want) {
		t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), want)
	}
}

// The service parts a job attribute refuses: addresses written as list
// items, the client giving one string, and a lookup of another region.
func TestEncodeJob_ServiceLookupErrors(t *testing.T) {
	t.Parallel()

	const otherRegion = `service_addresses(): the service_ref is of region "us", the job runs in "eu"; ` +
		`a lookup reads only its own region`

	tests := []struct {
		name      string
		variables string
		task      string
		err       string
	}{
		{
			name: "the items of a list of an encoder",
			task: `env { CFG = jsonencode({ peers = service_addresses("x") }) }`,
			err:  joinFirst,
		},
		{
			name: "an item of a longer list",
			task: `config { args = concat(["--peers"], service_addresses("p")) }`,
			err:  joinFirst,
		},
		{
			name: "an item of the list in a string",
			task: `env { A = "--peers=${service_addresses("p")[0]}" }`,
			err:  joinFirst,
		},
		{
			name:      "a service reference of another region",
			variables: serviceRef("us"),
			task:      `env { A = join(",", service_addresses(var.redis)) }`,
			err:       otherRegion,
		},
		{
			name: "no wait in a job attribute",
			task: `env { A = join(",", service_addresses("db", { wait = false })) }`,
			err:  "service_addresses(): wait = false is for a task template; a job attribute always waits",
		},
		{
			name:      "a service reference of another region in a task template",
			variables: serviceRef("us"),
			task: `template {
        destination = "local/env"
        data        = "HOSTS=${join(",", service_addresses(var.redis))}"
      }`,
			err: otherRegion,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, diags := evaluate(t, lookupModule(tt.variables, "", tt.task))
			if !strings.Contains(diags.Error(), tt.err) {
				t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), tt.err)
			}
		})
	}
}

// gateSpec is a job of the given namespace (none when empty) whose task has
// a template with the given text and blocks, the parts given as variables.
func gateSpec(t *testing.T, namespace, data, blocks string, parts map[string]runref.Part) host.JobSpec {
	t.Helper()

	if namespace != "" {
		namespace = "  namespace = \"" + namespace + "\"\n"
	}

	s := spec(t, "job \"web\" {\n"+namespace+"  group \"web\" {\n    task \"web\" {\n      driver = \"docker\"\n\n"+
		"      template {\n        destination = \"local/env\"\n        data        = \""+data+"\"\n      }\n"+
		blocks+"\n    }\n  }\n}\n")

	for name, p := range parts {
		s.EvalContext.Variables[name] = cty.StringVal(p.String())
	}

	return s
}

// gateTask decodes the job of gateSpec and returns its task.
func gateTask(t *testing.T, namespace, data, blocks string, parts map[string]runref.Part) *api.Task {
	t.Helper()

	decoded, diags := norcaapi.JobDecoder{}.DecodeJob(t.Context(), gateSpec(t, namespace, data, blocks, parts))
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	var job api.Job
	if err := json.Unmarshal(decoded.Spec, &job); err != nil {
		t.Fatal(err)
	}

	return job.TaskGroups[0].Tasks[0]
}

// A lookup option in a task template is the gate of the task (design
// service-lookups 15): the task gets a service lookup, which the template
// does not read, and the template keeps its dynamic lookup. A service_ref
// always gates, unless the call gave wait = false; a plain name only with
// wait = true, a min or a timeout, as datacenters and tag alone only filter
// its list. The gate has no scheme, port or separator.
func TestEncodeJob_TemplateGate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		part    runref.Part
		lookups []*api.ServiceLookup
		data    string // in the template data
	}{
		{
			name:    "a reference with a min",
			part:    runref.Part{Kind: runref.KindServices, Name: apiService, FromRef: true, Min: 2},
			lookups: []*api.ServiceLookup{{Service: apiService, Min: new(2)}},
			data:    rangeAPI,
		},
		{
			name: "the address options stay in the template",
			part: runref.Part{
				Kind: runref.KindServices, Name: apiService, FromRef: true, Scheme: "http", NoPort: true, Sep: " ", Joined: true,
			},
			lookups: []*api.ServiceLookup{{Service: apiService}},
			data:    "http://{{ .Address }}{{ end }}",
		},
		{
			name: "a name with a tag only filters",
			part: runref.Part{Kind: runref.KindService, Name: apiService, Tag: "v2"},
			data: `{{ if .Tags | contains "v2" }}`,
		},
		{
			name: "a name with datacenters only filters",
			part: runref.Part{Kind: runref.KindServices, Name: apiService, Datacenters: []string{dc1}},
			data: `regexMatch`,
		},
		{
			name:    "a name with a tag and wait = true",
			part:    runref.Part{Kind: runref.KindService, Name: apiService, Tag: "v2", Wait: true},
			lookups: []*api.ServiceLookup{{Service: apiService, Tag: "v2"}},
			data:    `{{ if .Tags | contains "v2" }}`,
		},
		{
			name:    "a name with wait = true",
			part:    runref.Part{Kind: runref.KindServices, Name: apiService, Wait: true},
			lookups: []*api.ServiceLookup{{Service: apiService}},
			data:    rangeAPI,
		},
		{
			name: "a reference with wait = false",
			part: runref.Part{Kind: runref.KindServices, Name: apiService, FromRef: true, Min: 2, NoWait: true},
			data: rangeAPI,
		},
		{
			name: "a name with exclude_self",
			part: runref.Part{Kind: runref.KindServices, Name: apiService, ExcludeSelf: true},
			data: rangeAPI,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			task := gateTask(t, "", "HOSTS=${rt}", "", map[string]runref.Part{"rt": tt.part})

			want, _ := canonicalLookups(tt.lookups...)
			checkLookups(t, task, want)

			data := *task.Templates[0].EmbeddedTmpl
			if strings.Contains(data, "${service.") {
				t.Errorf("template data = %q, want no reference to a lookup", data)
			}

			if !strings.Contains(data, tt.data) {
				t.Errorf("template data = %q, want it to contain %q", data, tt.data)
			}
		})
	}
}

// A gate and a lookup of a job attribute with the same options are one
// service lookup of the task, its label the same on every render: of a
// service_ref, and of one that names the namespace of the job, which the
// template clears and the gate keeps, as the job attribute does.
func TestEncodeJob_TemplateGateShared(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		namespace string // of the job
		ref       runref.Part
		lookup    *api.ServiceLookup
	}{
		{
			name:   "a reference",
			ref:    runref.Part{Kind: runref.KindServices, Name: apiService, FromRef: true, Min: 2},
			lookup: &api.ServiceLookup{Service: apiService, Min: new(2)},
		},
		{
			name:      "a reference of the namespace of the job",
			namespace: lookupNamespace,
			ref: runref.Part{
				Kind: runref.KindServices, Name: apiService, FromRef: true, Min: 2, Namespace: lookupNamespace, RefNamespace: true,
			},
			lookup: &api.ServiceLookup{Service: apiService, Namespace: lookupNamespace, Min: new(2)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			joined := tt.ref
			joined.Sep, joined.Joined = ",", true

			parts := map[string]runref.Part{"rt": tt.ref, "joined": joined}
			want, labels := canonicalLookups(tt.lookup)

			for range 2 {
				task := gateTask(t, tt.namespace, "HOSTS=${rt}", "      env {\n        A = \"${joined}\"\n      }", parts)
				checkLookups(t, task, want)

				if a := task.Env["A"]; a != "${service."+labels[0]+".addresses}" {
					t.Errorf("env A = %q, want the reference to the addresses of %s", a, labels[0])
				}

				if data := *task.Templates[0].EmbeddedTmpl; !strings.Contains(data, rangeAPI) {
					t.Errorf("template data = %q, want the lookup of api", data)
				}
			}
		})
	}
}

// gateModule is a module whose task template lists
// service_addresses(var.x), var.x a service_ref of the namespace and the
// region of the release with a min of 3 and the datacenter dc-1.
func gateModule() fstest.MapFS {
	return lookupModule(`variable "x" {
  type    = object({ service = string, namespace = string, region = string, min = number,
                     datacenters = list(string), shared = bool })
  default = { service = "api", namespace = "apps", region = "eu", min = 3, datacenters = ["dc-1"], shared = false }
}
`, "", `template {
        destination = "local/env"
        data        = "HOSTS=${join(",", service_addresses(var.x))}"
      }`)
}

// A service_ref in a task template, through a real evaluation of a module:
// the task gets one gate with the min of the reference, and the template
// keeps its dynamic range of nomadService.
func TestEncodeJob_TemplateGateOfModule(t *testing.T) {
	t.Parallel()

	res, diags := evaluate(t, gateModule())
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	task := firstJob(t, res).TaskGroups[0].Tasks[0]

	want, _ := canonicalLookups(&api.ServiceLookup{
		Service: apiService, Namespace: appsNamespace, Datacenters: []string{dc1}, Min: new(3),
	})
	checkLookups(t, task, want)

	data := *task.Templates[0].EmbeddedTmpl
	if !strings.Contains(data, `{{ $first := true }}{{ range nomadService "api" }}`) {
		t.Errorf("template data = %q, want the dynamic range of nomadService of api", data)
	}

	if strings.Contains(data, "${service.") {
		t.Errorf("template data = %q, want no reference to a lookup", data)
	}
}

// The gate of a template is a lookup of the task for what reads the
// services of a job (JobServicesOf), as a lookup of a job attribute is.
func TestJobServicesOf_TemplateGate(t *testing.T) {
	t.Parallel()

	res, diags := evaluate(t, gateModule())
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	got, err := norcaapi.JobServicesOf(host.Job{ID: appName, Namespace: appsNamespace, Spec: res.Resources[0].Spec})
	if err != nil {
		t.Fatal(err)
	}

	want := []host.LookupDecl{{Task: appName, Service: apiService, Namespace: appsNamespace, Datacenters: []string{dc1}}}
	if !reflect.DeepEqual(got.Lookups, want) {
		t.Errorf("lookups = %+v, want %+v", got.Lookups, want)
	}
}

// ownGroupJob is a job "web" whose task "web" in group "web" has a template
// with ${rt}, the blocks group in group "web" and task in task "web", and a
// group "other" whose task registers the service "elsewhere".
func ownGroupJob(group, task string) string {
	return `job "web" {
  group "web" {
` + group + `
    task "web" {
      driver = "docker"

      template {
        destination = "local/env"
        data        = "HOSTS=${rt}"
      }
` + task + `
    }
  }

  group "other" {
    task "other" {
      driver = "docker"

      service {
        name = "elsewhere"
      }
    }
  }
}
`
}

// A gate on a service the own group registers in a task, or in a group
// service with checks, can never be met: the job decoder refuses it, as
// Norca would with a generated label, and names wait = false. A group
// service without checks, wait = false and a service of another group are
// fine.
func TestEncodeJob_TemplateGateOwnGroup(t *testing.T) {
	t.Parallel()

	const (
		ownGroupErr = `template of task web: service_addresses(): service "api" is registered by group "web" ` +
			`(in a task or in a group service with checks), so the task cannot wait for it before it starts; ` +
			`give wait = false to read it without waiting`
		taskService  = "      service {\n        name = \"api\"\n      }\n"
		checkService = "    service {\n      name = \"api\"\n\n      check {\n        type     = \"tcp\"\n" +
			"        interval = \"10s\"\n        timeout  = \"2s\"\n      }\n    }\n"
		plainService = "    service {\n      name = \"api\"\n    }\n"
		sideTask     = "    task \"side\" {\n      driver = \"docker\"\n\n" + taskService + "    }\n"
	)

	ref := runref.Part{Kind: runref.KindServices, Name: apiService, FromRef: true}

	tests := []struct {
		name    string
		group   string
		task    string
		part    runref.Part
		lookups []*api.ServiceLookup
		err     string
	}{
		{name: "a service of the own task", task: taskService, part: ref, err: ownGroupErr},
		{
			name: "a plain name with a min, of the own task", task: taskService,
			part: runref.Part{Kind: runref.KindServices, Name: apiService, Min: 2}, err: ownGroupErr,
		},
		{
			name: "a plain name with a tag, of the own task, only filters", task: taskService,
			part: runref.Part{Kind: runref.KindServices, Name: apiService, Tag: "primary"},
		},
		{name: "a service of another task of the group", group: sideTask, part: ref, err: ownGroupErr},
		{name: "a group service with checks", group: checkService, part: ref, err: ownGroupErr},
		{
			name: "a group service of the namespace of the job", group: checkService,
			part: runref.Part{
				Kind: runref.KindServices, Name: apiService, FromRef: true, Namespace: "default", RefNamespace: true,
			},
			err: ownGroupErr,
		},
		{
			name: "a group service without checks", group: plainService, part: ref,
			lookups: []*api.ServiceLookup{{Service: apiService}},
		},
		{
			name: "wait = false", task: taskService,
			part: runref.Part{Kind: runref.KindServices, Name: apiService, FromRef: true, NoWait: true},
		},
		{
			name: "a service of another group", task: taskService,
			part:    runref.Part{Kind: runref.KindServices, Name: "elsewhere", FromRef: true},
			lookups: []*api.ServiceLookup{{Service: "elsewhere"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := spec(t, ownGroupJob(tt.group, tt.task))
			s.EvalContext.Variables["rigger"] = cty.ObjectVal(map[string]cty.Value{
				releaseKey: cty.StringVal("shop"), "namespace": cty.StringVal("default"),
			})
			s.EvalContext.Variables["rt"] = cty.StringVal(tt.part.String())

			decoded, diags := norcaapi.JobDecoder{}.DecodeJob(t.Context(), s)
			if tt.err != "" {
				if !strings.Contains(diags.Error(), tt.err) {
					t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), tt.err)
				}

				return
			}

			if diags.HasErrors() {
				t.Fatal(diags)
			}

			var job api.Job
			if err := json.Unmarshal(decoded.Spec, &job); err != nil {
				t.Fatal(err)
			}

			want, _ := canonicalLookups(tt.lookups...)
			checkLookups(t, job.TaskGroups[0].Tasks[0], want)
		})
	}
}

// Norca takes a gate on a service of the own group when another group of the
// job brings the service up without a wait for it, and so does the job decoder,
// wherever the other group is in the job.
func TestEncodeJob_TemplateGateOtherGroup(t *testing.T) {
	t.Parallel()

	const (
		service = "      service {\n        name = \"api\"\n      }\n"
		waits   = "      template {\n        destination = \"local/env\"\n        data        = \"HOSTS=${rt}\"\n      }\n"
		looksUp = "      service_lookup \"api\" {\n        service = \"api\"\n      }\n"
		checked = "    service {\n      name = \"api\"\n\n      check {\n        type     = \"tcp\"\n" +
			"        interval = \"10s\"\n        timeout  = \"2s\"\n      }\n    }\n"
		plain = "    service {\n      name = \"api\"\n    }\n"
	)

	group := func(name, services, task string) string {
		return "  group \"" + name + "\" {\n" + services + "    task \"" + name + "\" {\n      driver = \"docker\"\n\n" +
			task + "    }\n  }\n"
	}
	web := group("web", "", waits+service)

	tests := []struct {
		name   string
		groups string
		err    bool
	}{
		{name: "a task of a later group", groups: web + group("api", "", service)},
		{name: "a task of an earlier group", groups: group("api", "", service) + web},
		{name: "a group service with checks", groups: web + group("api", checked, "")},
		{name: "one that waits too, in a template", groups: web + group("api", "", waits+service), err: true},
		{name: "one that waits too, in a lookup", groups: web + group("api", checked, looksUp), err: true},
		{name: "one that waits, without checks", groups: web + group("api", plain, waits)},
		{name: "one with another service", groups: web + group("api", "", ""), err: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := spec(t, "job \"web\" {\n"+tt.groups+"}\n")
			s.EvalContext.Variables["rt"] = cty.StringVal(
				runref.Part{Kind: runref.KindServices, Name: apiService, FromRef: true}.String())

			_, diags := norcaapi.JobDecoder{}.DecodeJob(t.Context(), s)
			if got := strings.Contains(diags.Error(), `service "api" is registered by group`); got != tt.err || diags.HasErrors() != tt.err {
				t.Errorf("diagnostics = %q, want an error: %v", diags.Error(), tt.err)
			}
		})
	}
}

// The gate of a template is written by the helper of a job attribute: a
// timeout that is no duration fails as it does there.
func TestEncodeJob_TemplateGateTimeout(t *testing.T) {
	t.Parallel()

	s := gateSpec(t, "", "HOSTS=${rt}", "", map[string]runref.Part{
		"rt": {Kind: runref.KindServices, Name: apiService, Timeout: "soon"},
	})

	_, diags := norcaapi.JobDecoder{}.DecodeJob(t.Context(), s)

	const want = `template of task web: service_addresses(): the timeout "soon" is not a duration`
	if !strings.Contains(diags.Error(), want) {
		t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), want)
	}
}

func TestJobDecoder_MigrateRebalance(t *testing.T) {
	t.Parallel()

	src := strings.Replace(webJob, "  group \"web\" {", "  migrate {\n    rebalance = true\n  }\n\n  group \"web\" {", 1)

	job, diags := norcaapi.JobDecoder{}.DecodeJob(t.Context(), spec(t, src))
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	var decoded api.Job
	if err := json.Unmarshal(job.Spec, &decoded); err != nil {
		t.Fatalf("Spec is not the JSON of an API job: %v", err)
	}

	if decoded.Migrate == nil || decoded.Migrate.Rebalance == nil || !*decoded.Migrate.Rebalance {
		t.Errorf("Migrate = %+v, want Rebalance true", decoded.Migrate)
	}
}
