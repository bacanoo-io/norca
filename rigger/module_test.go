// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rigger_test

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// outputsFile is the file of the outputs of a module.
const outputsFile = "outputs.hcl"

func engine(t *testing.T) *rigger.Engine {
	t.Helper()

	e, err := rigger.New(rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}

	return e
}

func TestEngine_LoadModule(t *testing.T) {
	t.Parallel()

	m, diags := engine(t).LoadModule(t.Context(), os.DirFS("examples/registry/modules/redis"))
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if md := m.Metadata(); md.Name != "redis" || md.Version != "0.4.3" || md.License != "BSD-3-Clause" {
		t.Errorf("metadata = %+v", md)
	}

	vars := m.Variables()
	if len(vars) != 15 || vars[0].Name != "job_name" || vars[0].Required {
		t.Errorf("variables = %+v", vars)
	}

	for _, v := range vars {
		if v.Name == "redis_password" && !v.Sensitive {
			t.Error("redis_password is not sensitive")
		}
	}
}

// summaryModule is a module with variables of each kind of default, outputs
// and a README, as rigger show describes one.
var summaryModule = fstest.MapFS{
	metadataFile: {Data: []byte("module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n")},
	"variables.hcl": {Data: []byte(`variable "replicas" {
  type        = number
  default     = 2
  description = "How many run"
}

variable "name" {
  type = string
}

variable "password" {
  type      = string
  default   = "s3cret"
  sensitive = true
}

variable "tags" {
  type    = list(string)
  default = ["a", "b"]
}

variable "extra" {
  default = null
}
`)},
	outputsFile: {Data: []byte(`output "url" {
  value       = "http://${var.name}"
  description = "Where it answers"
}

output "token" {
  value     = var.password
  sensitive = true
}
`)},
	"README.md": {Data: []byte("# web\n")},
}

// The variables of a module say their default as JSON text, but that of a
// sensitive one, which is never shown.
func TestModule_Variables(t *testing.T) {
	t.Parallel()

	m, diags := engine(t).LoadModule(t.Context(), summaryModule)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	var got []string
	for _, v := range m.Variables() {
		got = append(got, fmt.Sprintf("%s %s %q required=%t sensitive=%t", v.Name, v.Type, v.Default, v.Required, v.Sensitive))
	}

	want := []string{
		`replicas number "2" required=false sensitive=false`,
		`name string "" required=true sensitive=false`,
		`password string "" required=false sensitive=true`,
		`tags list(string) "[\"a\",\"b\"]" required=false sensitive=false`,
		`extra any "null" required=false sensitive=false`,
	}

	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("Variables() =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The outputs of a module in the order of outputs.hcl, with what they say
// of themselves; nothing is evaluated.
func TestModule_Outputs(t *testing.T) {
	t.Parallel()

	m, diags := engine(t).LoadModule(t.Context(), summaryModule)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	got := fmt.Sprintf("%+v", m.Outputs())
	if want := "[{Name:url Description:Where it answers Sensitive:false} {Name:token Description: Sensitive:true}]"; got != want {
		t.Errorf("Outputs() = %s, want %s", got, want)
	}
}

func TestModule_Readme(t *testing.T) {
	t.Parallel()

	m, diags := engine(t).LoadModule(t.Context(), summaryModule)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if readme, err := m.Readme(); err != nil || string(readme) != "# web\n" {
		t.Errorf("Readme() = %q, %v", readme, err)
	}

	bare, diags := engine(t).LoadModule(t.Context(), fstest.MapFS{metadataFile: summaryModule[metadataFile]})
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if _, err := bare.Readme(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Readme() of a module without one = %v, want fs.ErrNotExist", err)
	}
}

// Every module of examples/ validates: its icon and its example values.
func TestEngine_ValidateModule_Examples(t *testing.T) {
	t.Parallel()

	for _, dir := range []string{
		"module/web", "registry/modules/redis", "registry/modules/nats", "registry/modules/postgres",
		"registry/modules/lib/placement",
	} {
		t.Run(dir, func(t *testing.T) {
			t.Parallel()

			e := engine(t)

			m, diags := e.LoadModuleAt(t.Context(), os.DirFS("examples"), dir)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if diags := e.ValidateModule(t.Context(), m); diags.HasErrors() {
				t.Error(diags)
			}
		})
	}
}

// A task of Norca has its environment as NORCA_*: a module that reads a
// NOMAD_* variable gets an empty value. The redis module 0.4.0 wrote the
// port of its server from NOMAD_PORT_db, and Redis refused the configuration.
func TestModules_ReadNoNomadEnvironment(t *testing.T) {
	t.Parallel()

	nomadEnv := regexp.MustCompile(`\bNOMAD_[A-Z]`)

	fsys := os.DirFS("examples")

	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path.Ext(p) != ".hcl" {
			return err
		}

		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}

		for i, line := range strings.Split(string(data), "\n") {
			if nomadEnv.MatchString(line) {
				t.Errorf("examples/%s:%d names a NOMAD_ variable, which no task has (NORCA_ is the prefix): %s", p, i+1, strings.TrimSpace(line))
			}
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A module whose defaults do not evaluate is not valid, examples or not.
func TestEngine_ValidateModule_Defaults(t *testing.T) {
	t.Parallel()

	const metadata = "module {\n  name = \"app\"\n  version = \"1.0.0\"\n}\n"

	tests := []struct {
		name, variables, expected string
	}{
		{name: "defaults that evaluate", variables: "variable \"n\" {\n  type    = string\n  default = \"1\"\n}\n"},
		{name: "defaults that do not", variables: "variable \"n\" {\n  type    = string\n  default = \"x\"\n}\n", expected: "Invalid function argument"},
		{name: "a required variable", variables: "variable \"n\" {\n  type = string\n}\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			e := engine(t)

			m, diags := e.LoadModule(t.Context(), fstest.MapFS{
				metadataFile:  {Data: []byte(metadata)},
				variablesFile: {Data: []byte(tt.variables)},
				outputsFile:   {Data: []byte("output \"n\" {\n  value = tonumber(var.n)\n}\n")},
			})
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			diags = e.ValidateModule(t.Context(), m)

			if tt.expected == "" {
				if diags.HasErrors() {
					t.Error(diags)
				}

				return
			}

			if !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), tt.expected)
			}
		})
	}
}

// The example stack of 2026-11-27 had a resource of the kind audit, which
// the loader takes and the release API of Norca does not: the stack
// validated and failed its apply. An engine given the kinds of its host
// refuses such a resource where it validates and evaluates, once, even
// when it is not enabled; an engine without them takes every kind.
func TestEngine_ValidateModule_Kinds(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		metadataFile:         {Data: []byte("module {\n  name = \"shop\"\n  version = \"1.0.0\"\n}\n")},
		"shop.audit.hcl":     {Data: []byte("audit \"shop\" {\n  enabled = false\n  keep    = \"90d\"\n}\n")},
		"shop.namespace.hcl": {Data: []byte("namespace \"shop\" {\n  description = \"the shop\"\n}\n")},
	}

	tests := []struct {
		name     string
		kinds    []resource.Kind
		expected string
	}{
		{name: "kinds of the host", kinds: resource.Builtin(), expected: "The resource shop is of the kind audit, which this host cannot apply"},
		{name: "every kind", kinds: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			opts := []rigger.Option{rigger.WithLogger(slog.New(slog.DiscardHandler))}
			if tt.kinds != nil {
				opts = append(opts, rigger.WithKinds(tt.kinds...))
			}

			e, err := rigger.New(opts...)
			if err != nil {
				t.Fatal(err)
			}

			m, diags := e.LoadModule(t.Context(), files)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			validated := e.ValidateModule(t.Context(), m)
			_, evaluated := e.Evaluate(t.Context(), m, rigger.Install{Release: "shop", Namespace: defaultKey, Region: "global"})

			for what, diags := range map[string]hcl.Diagnostics{"ValidateModule": validated, "Evaluate": evaluated} {
				if tt.expected == "" {
					if diags.HasErrors() {
						t.Errorf("%s() = %v, want no error", what, diags)
					}

					continue
				}

				if len(diags) != 1 || !strings.Contains(diags[0].Detail, tt.expected) {
					t.Errorf("%s() = %v, want one error that contains %q", what, diags, tt.expected)
				}
			}
		})
	}
}

func icon(t *testing.T, w, h int) []byte {
	t.Helper()

	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

func TestEngine_ValidateModule_Icon(t *testing.T) {
	t.Parallel()

	const metadata = "module {\n  name = \"app\"\n  version = \"1.0.0\"\n}\n"

	tests := []struct {
		name     string
		icon     []byte
		expected string
	}{
		{name: "64 by 64", icon: icon(t, 64, 64)},
		{name: "another size", icon: icon(t, 128, 64), expected: "is 128x64 pixels, not 64x64"},
		{name: "not a PNG", icon: []byte("<svg/>"), expected: "is not a PNG"},
		{name: "too large", icon: make([]byte, 33<<10), expected: "more than 32768"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			e := engine(t)

			m, diags := e.LoadModule(t.Context(), fstest.MapFS{
				metadataFile: {Data: []byte(metadata)},
				"icon.png":   {Data: tt.icon},
			})
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			diags = e.ValidateModule(t.Context(), m)

			if tt.expected == "" {
				if diags.HasErrors() {
					t.Error(diags)
				}

				return
			}

			if !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), tt.expected)
			}
		})
	}
}

// sizedModule is a module whose variable size is "s" by default, with the
// output size, and the files of regions/ given.
func sizedModule(regions map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{
		metadataFile:          {Data: []byte("module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n")},
		variablesFile:         {Data: []byte("variable \"size\" {\n  type    = string\n  default = \"s\"\n}\n\nvariable \"count\" {\n  type    = number\n  default = 1\n}\n")},
		"web.var.hcl":         {Data: []byte("variable \"web\" {\n  path = \"apps/web\"\n\n  items {\n    size  = var.size\n    count = var.count\n  }\n}\n")},
		outputsFile:           {Data: []byte("output \"size\" {\n  value = var.size\n}\n")},
		"examples/a.vars.hcl": {Data: []byte("count = 2\n")},
	}

	for name, data := range regions {
		fsys[name] = &fstest.MapFile{Data: []byte(data)}
	}

	return fsys
}

// The values of a module in a region, regions/<region>.vars.hcl of the
// module, go over its defaults and under the values its release is given:
// a release in eu has the size of the file of eu, one given a size has that
// size, and one in us, of no file, the default. As the release of a stack
// and as an install alike.
func TestModule_RegionValues(t *testing.T) {
	t.Parallel()

	const euValues = "size = \"m\"\n"

	tests := []struct {
		name, region, given, want string
	}{
		{name: "in eu", region: "eu", want: `"m"`},
		{name: "given a size in eu", region: "eu", given: "l", want: `"l"`},
		{name: "in us", region: "us", want: `"s"`},
	}

	for _, tt := range tests {
		t.Run(tt.name+"/stack", func(t *testing.T) {
			t.Parallel()

			values := "{ replicas = var.replicas }"
			if tt.given != "" {
				values = fmt.Sprintf("{ replicas = var.replicas, size = %q }", tt.given)
			}

			files := regionalStack(tt.region, map[string]string{
				"modules/web/regions/eu.vars.hcl": euValues,
				"stack.hcl": fmt.Sprintf("rigger {\n  name      = \"regional\"\n  region    = %q\n  namespace = \"apps\"\n}\n\n"+
					"module \"web\" {\n  source = \"./modules/web\"\n  values = %s\n}\n", tt.region, values),
			})

			plan := planOf(t, regionalEngine(t, newFakeCluster(), "", false), files, nil)
			if got, want := outputValues(plan), "size="+tt.want; !strings.Contains(got, want) {
				t.Errorf("outputs = %s, want %s", got, want)
			}
		})

		t.Run(tt.name+"/install", func(t *testing.T) {
			t.Parallel()

			e := engine(t)

			m, diags := e.LoadModule(t.Context(), sizedModule(map[string]string{euFile: euValues}))
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			in := rigger.Install{Release: webName, Namespace: "apps", Region: tt.region}
			if tt.given != "" {
				in.Values = rigger.Values{"size": {Value: cty.StringVal(tt.given)}}
			}

			res, diags := e.Evaluate(t.Context(), m, in)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			if len(res.Outputs) != 1 || string(res.Outputs[0].Value) != tt.want {
				t.Errorf("outputs = %+v, want size %s", res.Outputs, tt.want)
			}
		})
	}
}

// ValidateModule checks each file of regions/ of a module: a value of no
// variable or of the wrong type fails it, and the error names the file. A
// file that fits is valid.
func TestValidateModule_RegionFiles(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		regions  map[string]string
		expected []string // empty for a module that validates
	}{
		{name: "files that fit", regions: map[string]string{euFile: "size = \"m\"\n", usFile: "count = 3\n"}},
		{name: "no variable", regions: map[string]string{euFile: "size = \"m\"\n", usFile: "colour = \"red\"\n"}, expected: []string{usFile, `"colour"`}},
		{name: "wrong type", regions: map[string]string{usFile: "count = \"many\"\n"}, expected: []string{usFile, "var.count"}},
		{name: "of global", regions: map[string]string{globalFile: "count = \"many\"\n"}, expected: []string{globalFile}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			e := engine(t)

			m, diags := e.LoadModule(t.Context(), sizedModule(tt.regions))
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			diags = e.ValidateModule(t.Context(), m)
			if len(tt.expected) == 0 {
				if diags.HasErrors() {
					t.Errorf("ValidateModule = %v, want it valid", diags)
				}

				return
			}

			for _, want := range tt.expected {
				if !strings.Contains(diags.Error(), want) {
					t.Errorf("ValidateModule = %q, want an error that names %s", diags.Error(), want)
				}
			}
		})
	}
}

// regions/ of a module holds a file <region>.vars.hcl for each region and
// nothing else: any other entry fails the load, which names it; a name that
// starts with a dot is left out.
func TestEngine_LoadModule_RegionsBadEntry(t *testing.T) {
	t.Parallel()

	for _, entry := range []string{"regions/notes.md", "regions/eu.hcl", "regions/eu/extra.vars.hcl"} {
		t.Run(entry, func(t *testing.T) {
			t.Parallel()

			_, diags := engine(t).LoadModule(t.Context(), sizedModule(map[string]string{entry: "size = \"m\"\n"}))
			if !diags.HasErrors() || !strings.Contains(diags.Error(), strings.TrimSuffix(entry, "/extra.vars.hcl")) {
				t.Errorf("diagnostics = %q, want an error that names %s", diags.Error(), entry)
			}
		})
	}

	if _, diags := engine(t).LoadModule(t.Context(), sizedModule(map[string]string{"regions/.keep": ""})); diags.HasErrors() {
		t.Errorf("a hidden file of regions/: %v", diags)
	}
}
