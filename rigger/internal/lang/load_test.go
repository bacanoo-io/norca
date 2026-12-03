// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package lang_test

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bacanoo-io/norca/rigger/internal/lang"
	"github.com/bacanoo-io/norca/rigger/resource"
)

var limits = lang.Limits{ModuleBytes: 16 << 20, FileBytes: 1 << 20}

// The modules of examples/ load without an error.
func TestLoad_Examples(t *testing.T) {
	t.Parallel()

	dirs := []string{
		"module/web",
		"registry/modules/redis",
		"registry/modules/nats",
		"registry/modules/postgres",
		"registry/modules/lib/placement",
		"registry/stacks/observability/modules/dashboards",
		"stack/platform/modules/shop-api",
		"stack/platform/modules/shop-worker",
	}

	for _, dir := range dirs {
		t.Run(dir, func(t *testing.T) {
			t.Parallel()

			m, diags := lang.LoadAt(t.Context(), os.DirFS("../../examples"), dir, limits)
			for _, d := range diags {
				t.Errorf("%s", d)
			}

			t.Logf("%s %s: %d variables, %d rules, %d resources, %d examples, %d tests",
				m.Metadata.Name, m.Metadata.Version, len(m.Variables), len(m.Rules), len(m.Resources), len(m.Examples), len(m.Tests))
		})
	}
}

const metadata = `module {
  name    = "app"
  version = "1.0.0"
}
`

const (
	metadataHCL  = "metadata.hcl"
	variablesHCL = "variables.hcl"
)

type loadErrorCase struct {
	name     string
	files    fstest.MapFS
	limits   lang.Limits
	expected string
}

// loadErrorCases are modules that Load refuses, and why.
func loadErrorCases() []loadErrorCase {
	return []loadErrorCase{
		{
			name:     "no metadata",
			files:    fstest.MapFS{variablesHCL: {Data: []byte("")}},
			expected: "Missing metadata.hcl",
		},
		{
			name:     "no module block",
			files:    fstest.MapFS{metadataHCL: {Data: []byte("ui {}\n")}},
			expected: "Missing module block",
		},
		{
			name:     "invalid version",
			files:    fstest.MapFS{metadataHCL: {Data: []byte("module {\n  name = \"app\"\n  version = \"1\"\n}\n")}},
			expected: "Invalid version",
		},
		{
			name:     "unknown file",
			files:    fstest.MapFS{metadataHCL: {Data: []byte(metadata)}, "job.nomad.tpl": {Data: []byte("")}},
			expected: "job.nomad.tpl is not a file a module may have",
		},
		{
			name:     "unknown directory",
			files:    fstest.MapFS{metadataHCL: {Data: []byte(metadata)}, "templates/x.hcl": {Data: []byte("")}},
			expected: "templates is not a directory a module may have",
		},
		{
			name: "label and file name differ",
			files: fstest.MapFS{
				metadataHCL:     {Data: []byte(metadata)},
				"web.norca.hcl": {Data: []byte("job \"api\" {}\n")},
			},
			expected: `labelled "api"; the file says "web"`,
		},
		{
			name: "two resources in a file",
			files: fstest.MapFS{
				metadataHCL: {Data: []byte(metadata)},
				"x.acl.hcl": {Data: []byte("policy \"x\" {}\npolicy \"x\" {}\n")},
			},
			expected: "One resource per file",
		},
		{
			name: "a block in the wrong file",
			files: fstest.MapFS{
				metadataHCL:  {Data: []byte(metadata)},
				"locals.hcl": {Data: []byte("job \"x\" {}\n")},
			},
			expected: `Blocks of type "job" are not expected here`,
		},
		{
			name: "validation does not fit the type",
			files: fstest.MapFS{
				metadataHCL:  {Data: []byte(metadata)},
				variablesHCL: {Data: []byte("variable \"n\" {\n  type = number\n  validation {\n    pattern = \"x\"\n  }\n}\n")},
			},
			expected: "pattern, min_length and max_length applies to a string, not to number",
		},
		{
			name: "unknown attribute of the ui",
			files: fstest.MapFS{
				metadataHCL:  {Data: []byte(metadata)},
				variablesHCL: {Data: []byte("variable \"n\" {\n  ui {\n    options = []\n  }\n}\n")},
			},
			expected: `An argument named "options" is not expected here`,
		},
		{
			name: "duplicate variable",
			files: fstest.MapFS{
				metadataHCL:  {Data: []byte(metadata)},
				variablesHCL: {Data: []byte("variable \"n\" {}\nvariable \"n\" {}\n")},
			},
			expected: "Duplicate variable",
		},
		{
			name: "default of the wrong type",
			files: fstest.MapFS{
				metadataHCL:  {Data: []byte(metadata)},
				variablesHCL: {Data: []byte("variable \"n\" {\n  type = number\n  default = \"x\"\n}\n")},
			},
			expected: "The default is not a number",
		},
		{
			// Review of fix/rigger-review-2026-12-01, item A3: a string
			// default of a number is a number once converted.
			name: "a default of a number given as a string of too many digits",
			files: fstest.MapFS{
				metadataHCL: {Data: []byte(metadata)},
				variablesHCL: {Data: []byte(
					"variable \"n\" {\n  type    = list(number)\n  default = [\"1\", \"1e100000\"]\n}\n")},
			},
			expected: "Invalid default; The default: the number has more than 1000 digits, the limit of the engine.",
		},
		{
			name:     "a category of no list",
			files:    fstest.MapFS{metadataHCL: {Data: []byte("module {\n  name     = \"app\"\n  version  = \"1.0.0\"\n  category = \"databases\"\n}\n")}},
			expected: `"databases" is not a category: application, database,`,
		},
		{
			name: "a file too large",
			files: fstest.MapFS{
				metadataHCL: {Data: []byte(metadata)},
				"files/big": {Data: make([]byte, 100)},
			},
			limits:   lang.Limits{ModuleBytes: 1000, FileBytes: 99},
			expected: "files/big has 100 bytes, more than the 99 a file may have",
		},
		{
			name: "a module too large",
			files: fstest.MapFS{
				metadataHCL: {Data: []byte(metadata)},
				"files/big": {Data: make([]byte, 100)},
			},
			limits:   lang.Limits{ModuleBytes: 100, FileBytes: 1000},
			expected: "more than the 100 bytes a module may have",
		},
	}
}

func TestLoad_Errors(t *testing.T) {
	t.Parallel()

	for _, tt := range loadErrorCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			l := limits
			if tt.limits != (lang.Limits{}) {
				l = tt.limits
			}

			_, diags := lang.Load(t.Context(), tt.files, l)
			if !diags.HasErrors() {
				t.Fatal("Load() gave no error")
			}

			if !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("diagnostics = %q, want them to contain %q", diags.Error(), tt.expected)
			}
		})
	}
}

// The ACL roles, auth methods and binding rules of a module are in files
// of their own, as the ACL policies are: <name>.role.hcl with a role block,
// <name>.auth.hcl with an auth_method block and <name>.binding.hcl with a
// binding_rule block.
func TestLoad_ACLKinds(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		metadataHCL:          {Data: []byte(metadata)},
		"ops.role.hcl":       {Data: []byte("role \"ops\" {\n  policies = [\"read\"]\n}\n")},
		"sso.auth.hcl":       {Data: []byte("auth_method \"sso\" {\n  type = \"OIDC\"\n}\n")},
		"admins.binding.hcl": {Data: []byte("binding_rule \"admins\" {\n  auth_method = \"sso\"\n}\n")},
	}

	m, diags := lang.Load(t.Context(), files, limits)
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}

	got := map[string]resource.Kind{}
	for _, r := range m.Resources {
		got[r.Name] = r.Type.Kind
	}

	want := map[string]resource.Kind{
		"ops": resource.KindACLRole, "sso": resource.KindACLAuthMethod, "admins": resource.KindACLBindingRule,
	}
	if !maps.Equal(got, want) {
		t.Errorf("resources = %v, want %v", got, want)
	}

	// Each file holds its own block only.
	wrong := fstest.MapFS{
		metadataHCL:    {Data: []byte(metadata)},
		"sso.auth.hcl": {Data: []byte("role \"sso\" {}\n")},
	}

	if _, diags := lang.Load(t.Context(), wrong, limits); !strings.Contains(diags.Error(), `Blocks of type "role" are not expected here`) {
		t.Errorf("diagnostics = %q, want the role block refused", diags.Error())
	}
}

// A node pool is in a file of its own, <name>.pool.hcl, with a node_pool
// block, as norca node pool apply reads it.
func TestLoad_NodePool(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		metadataHCL:    {Data: []byte(metadata)},
		"gpu.pool.hcl": {Data: []byte("node_pool \"gpu\" {\n  description = \"GPU nodes\"\n}\n")},
	}

	m, diags := lang.Load(t.Context(), files, limits)
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}

	if len(m.Resources) != 1 || m.Resources[0].Name != "gpu" || m.Resources[0].Type.Kind != resource.KindNodePool {
		t.Errorf("resources = %+v", m.Resources)
	}
}

// The network policies, admin network policies and service intentions of
// a module are in files of their own: <name>.network.hcl with a
// network_policy block, <name>.admin-network.hcl with an
// admin_network_policy block, <name>.intention.hcl with an intention block.
func TestLoad_NetworkKinds(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		metadataHCL:                     {Data: []byte(metadata)},
		"db.network.hcl":                {Data: []byte("network_policy \"db\" {\n  default_deny = [\"ingress\"]\n}\n")},
		"no-metadata.admin-network.hcl": {Data: []byte("admin_network_policy \"no-metadata\" {\n  priority = 1\n}\n")},
		"web-db.intention.hcl":          {Data: []byte("intention \"web-db\" {\n  source = \"web\"\n}\n")},
	}

	m, diags := lang.Load(t.Context(), files, limits)
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}

	got := map[string]resource.Kind{}
	for _, r := range m.Resources {
		got[r.Name] = r.Type.Kind
	}

	want := map[string]resource.Kind{
		"db": resource.KindNetworkPolicy, "no-metadata": resource.KindAdminNetworkPolicy, "web-db": resource.KindServiceIntention,
	}
	if !maps.Equal(got, want) {
		t.Errorf("resources = %v, want %v", got, want)
	}
}

// A CSI volume is in a file of its own, <name>.volume.hcl, with a volume
// block; the scheduler and the autopilot configuration, which exist once in
// a region, in <name>.scheduler.hcl and <name>.autopilot.hcl with a
// scheduler_config and an autopilot_config block without a label.
func TestLoad_VolumeAndOperatorKinds(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		metadataHCL:             {Data: []byte(metadata)},
		"data.volume.hcl":       {Data: []byte("volume \"data\" {\n  type = \"csi\"\n}\n")},
		"cluster.scheduler.hcl": {Data: []byte("scheduler_config {\n  memory_oversubscription_enabled = true\n}\n")},
		"cluster.autopilot.hcl": {Data: []byte("autopilot_config {\n  max_trailing_logs = 500\n}\n")},
	}

	m, diags := lang.Load(t.Context(), files, limits)
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}

	got := map[string]resource.Kind{}
	for _, r := range m.Resources {
		got[string(r.Type.Kind)+" "+r.Name] = r.Type.Kind
	}

	want := map[string]resource.Kind{
		"volume data":              resource.KindVolume,
		"scheduler-config cluster": resource.KindSchedulerConfig,
		"autopilot-config cluster": resource.KindAutopilotConfig,
	}
	if !maps.Equal(got, want) {
		t.Errorf("resources = %v, want %v", got, want)
	}

	for name, src := range map[string]string{
		"cluster.scheduler.hcl": "scheduler_config \"cluster\" {\n  pause_eval_broker = true\n}\n",
		"data.volume.hcl":       "volume {\n  type = \"csi\"\n}\n",
	} {
		_, diags := lang.Load(t.Context(), fstest.MapFS{metadataHCL: {Data: []byte(metadata)}, name: {Data: []byte(src)}}, limits)
		if !diags.HasErrors() {
			t.Errorf("%s: the block is taken with the wrong labels", name)
		}
	}
}

// A key of the Consul KV is in a file <name>.kv.hcl with a kv_entry block
// labelled with the key, which need not be the name of the file: a key
// holds slashes and dots.
func TestLoad_KVEntry(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		metadataHCL:        {Data: []byte(metadata)},
		"db-config.kv.hcl": {Data: []byte("kv_entry \"app/config/db.json\" {\n  value = \"{}\"\n}\n")},
	}

	m, diags := lang.Load(t.Context(), files, limits)
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}

	if len(m.Resources) != 1 {
		t.Fatalf("resources = %d, want 1", len(m.Resources))
	}

	r := m.Resources[0]
	if r.Type.Kind != resource.KindKVEntry || r.Name != "db-config" || r.Block.Labels[0] != "app/config/db.json" {
		t.Errorf("resource = %s %s labelled %v, want kv-entry db-config labelled app/config/db.json", r.Type.Kind, r.Name, r.Block.Labels)
	}

	_, diags = lang.Load(t.Context(), fstest.MapFS{
		metadataHCL:        {Data: []byte(metadata)},
		"db-config.kv.hcl": {Data: []byte("kv_entry {\n  value = \"{}\"\n}\n")},
	}, limits)
	if !diags.HasErrors() {
		t.Error("a kv_entry without its key is taken")
	}
}

// writeFiles writes the files into dir.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()

	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// symlink makes link a symbolic link to target, or skips the test where
// the system does not let it (Windows without the right).
func symlink(t *testing.T, target, link string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, link); err != nil {
		t.Skipf("no symbolic link here: %v", err)
	}
}

// A directory on disk is read as a fetched tree is: of regular files and
// directories. A symbolic link is refused where the module, a child module
// or a stack is read, by the digest and by CheckPath, so file() does not
// read through one (review 2026-11-28 R8).
func TestLoad_SymbolicLinks(t *testing.T) {
	t.Parallel()

	const notRegular = "not a regular file or directory"

	outside := t.TempDir()
	writeFiles(t, outside, map[string]string{
		"key":                 "secret",
		"big.hcl":             "job \"x\" {\n}\n# " + strings.Repeat("x", 2000) + "\n",
		"lib/metadata.hcl":    "module {\n  name    = \"lib\"\n  version = \"1.0.0\"\n  library = true\n}\n",
		"stack/variables.hcl": "variable \"x\" {\n  default = 1\n}\n",
	})

	module := func(t *testing.T) string {
		t.Helper()

		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{"m/metadata.hcl": "module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n"})

		return dir
	}

	t.Run("a file of the module", func(t *testing.T) {
		t.Parallel()

		dir := module(t)
		symlink(t, filepath.Join(outside, "key"), filepath.Join(dir, "m", "files", "key"))

		fsys := os.DirFS(filepath.Join(dir, "m"))

		_, diags := lang.Load(t.Context(), fsys, limits)
		if !strings.Contains(diags.Error(), notRegular) {
			t.Errorf("Load() = %q, want %q", diags.Error(), notRegular)
		}

		if err := lang.CheckPath(fsys, ".", "files/key"); err == nil || !strings.Contains(err.Error(), notRegular) {
			t.Errorf("CheckPath() = %v, want %q", err, notRegular)
		}
	})

	t.Run("a resource file", func(t *testing.T) {
		t.Parallel()

		dir := module(t)
		symlink(t, filepath.Join(outside, "big.hcl"), filepath.Join(dir, "m", "x.norca.hcl"))

		_, diags := lang.Load(t.Context(), os.DirFS(filepath.Join(dir, "m")), lang.Limits{ModuleBytes: 16 << 20, FileBytes: 1000})
		if !strings.Contains(diags.Error(), notRegular) {
			t.Errorf("Load() = %q, want %q", diags.Error(), notRegular)
		}
	})

	t.Run("a child module", func(t *testing.T) {
		t.Parallel()

		dir := module(t)
		writeFiles(t, dir, map[string]string{"m/modules.hcl": "module \"lib\" {\n  source = \"../lib\"\n}\n"})
		symlink(t, filepath.Join(outside, "lib"), filepath.Join(dir, "lib"))

		_, diags := lang.LoadAt(t.Context(), os.DirFS(dir), "m", limits)
		if !strings.Contains(diags.Error(), notRegular) {
			t.Errorf("LoadAt() = %q, want %q", diags.Error(), notRegular)
		}
	})

	t.Run("the digest", func(t *testing.T) {
		t.Parallel()

		dir := module(t)
		symlink(t, filepath.Join(outside, "key"), filepath.Join(dir, "m", "README.md"))

		m := &lang.Module{FS: os.DirFS(filepath.Join(dir, "m"))}
		if _, err := lang.Digest(m); err == nil || !strings.Contains(err.Error(), notRegular) {
			t.Errorf("Digest() = %v, want %q", err, notRegular)
		}
	})

	t.Run("a file of a stack", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{stackHCL: "rigger {\n  name = \"s\"\n}\n"})
		symlink(t, filepath.Join(outside, "stack", "variables.hcl"), filepath.Join(dir, "s", "variables.hcl"))

		_, diags := lang.LoadStack(t.Context(), os.DirFS(dir), "s", limits)
		if !strings.Contains(diags.Error(), notRegular) {
			t.Errorf("LoadStack() = %q, want %q", diags.Error(), notRegular)
		}
	})
}

// Two output or check blocks of one name are an error of the load, of a
// module and of a stack, as blocks with the same labels are elsewhere
// (review 2026-11-28 R49): module.x.o read the last one.
func TestLoad_DuplicateBlocks(t *testing.T) {
	t.Parallel()

	const (
		outputs = "output \"o\" {\n  value = 1\n}\n\noutput \"o\" {\n  value = 2\n}\n"
		checks  = "check \"c\" {\n  condition     = true\n  error_message = \"x\"\n}\n\n" +
			"check \"c\" {\n  condition     = true\n  error_message = \"y\"\n}\n"
	)

	tests := []struct {
		name     string
		file     string
		src      string
		expected string
	}{
		{name: "outputs", file: "outputs.hcl", src: outputs, expected: `Duplicate output; output "o" is declared already at`},
		{name: "checks", file: "locals.hcl", src: checks, expected: `Duplicate check; check "c" is declared already at`},
	}

	for _, tt := range tests {
		t.Run("module "+tt.name, func(t *testing.T) {
			t.Parallel()

			_, diags := lang.Load(t.Context(), fstest.MapFS{
				metadataHCL: {Data: []byte("module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n")},
				tt.file:     {Data: []byte(tt.src)},
			}, limits)
			if !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("Load() = %q, want %q", diags.Error(), tt.expected)
			}
		})

		t.Run("stack "+tt.name, func(t *testing.T) {
			t.Parallel()

			_, diags := lang.LoadStack(t.Context(), fstest.MapFS{
				stackHCL:       {Data: []byte("rigger {\n  name = \"s\"\n}\n")},
				"s/" + tt.file: {Data: []byte(tt.src)},
			}, "s", limits)
			if !strings.Contains(diags.Error(), tt.expected) {
				t.Errorf("LoadStack() = %q, want %q", diags.Error(), tt.expected)
			}
		})
	}
}

// A module holds any file under examples/ and tests/, in directories of
// their own too: fixtures and a readme beside the tests (design 4.5; D6.15
// of the review of 2026-11-28, decided 2026-12-01). Only examples/*.vars.hcl
// are value files, and tests/*.riggertest.hcl tests.
func TestLoad_ExamplesAndTestsHoldAnyFile(t *testing.T) {
	t.Parallel()

	m, diags := lang.Load(t.Context(), fstest.MapFS{
		metadataHCL:                         {Data: []byte("module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n")},
		"examples/small.vars.hcl":           {Data: []byte("\n")},
		"examples/README.md":                {Data: []byte("# Examples\n")},
		"examples/data/fixture.json":        {Data: []byte("{}\n")},
		"tests/basic.riggertest.hcl":        {Data: []byte("\n")},
		"tests/README.md":                   {Data: []byte("# Tests\n")},
		"tests/fixtures/expected.json":      {Data: []byte("{}\n")},
		"tests/fixtures/old.riggertest.hcl": {Data: []byte("not parsed\n")},
	}, limits)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if got := strings.Join(append(m.Examples, m.Tests...), " "); got != "examples/small.vars.hcl tests/basic.riggertest.hcl" {
		t.Errorf("examples and tests = %q", got)
	}

	digest, err := lang.Digest(m)
	if err != nil {
		t.Fatal(err)
	}

	without, _ := lang.Load(t.Context(), fstest.MapFS{
		metadataHCL:                  {Data: []byte("module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n")},
		"examples/small.vars.hcl":    {Data: []byte("\n")},
		"tests/basic.riggertest.hcl": {Data: []byte("\n")},
	}, limits)

	if other, _ := lang.Digest(without); other == digest {
		t.Error("the digest does not cover the other files of examples/ and tests/")
	}
}

func TestLoad_Variables(t *testing.T) {
	t.Parallel()

	m, diags := lang.Load(t.Context(), os.DirFS("../../examples/registry/modules/redis"), limits)
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	v, ok := m.Variable("redis_password")
	if !ok || !v.Sensitive || v.Default.AsString() != "" {
		t.Errorf("redis_password = %+v, want a sensitive string with an empty default", v)
	}

	v, ok = m.Variable("network_mode")
	if !ok || len(v.Validation.OneOf) != 2 {
		t.Errorf("network_mode = %+v, want two options in one_of", v)
	}

	if _, ok := m.Variable("namespace"); ok {
		t.Error("namespace is a variable; it is the release's")
	}

	if len(m.Tabs) != 5 || m.Tabs[0].Label != "General" {
		t.Errorf("tabs = %+v", m.Tabs)
	}
}
