// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func testTaskSecret() *TaskSecret {
	return &TaskSecret{
		Name:  "db",
		Path:  "jobs/${job}/db",
		Files: []*TaskSecretFile{{Destination: "secrets/db.env"}},
		Env:   map[string]string{"DB_PASSWORD": "password"},
	}
}

func TestTaskSecret_CanonicalizeValidate(t *testing.T) {
	ci.Parallel(t)

	s := testTaskSecret()
	s.Canonicalize()
	must.Eq(t, SecretChangeModeRestart, s.ChangeMode)
	must.Eq(t, DefaultSecretTimeout, s.Timeout)
	must.Eq(t, SecretFileFormatEnv, s.Files[0].Format)
	must.NoError(t, s.Validate())

	cases := []struct {
		name   string
		modify func(*TaskSecret)
		err    string
	}{
		{"name", func(s *TaskSecret) { s.Name = "a b" }, "invalid secret name"},
		{"no path", func(s *TaskSecret) { s.Path = "" }, "secret requires a path"},
		{"unknown placeholder", func(s *TaskSecret) { s.Path = "jobs/${NORCA_JOB_ID}/db" }, "only the ${job}"},
		{"norca path", func(s *TaskSecret) { s.Provider = "norca"; s.Path = "kv/../db" }, "invalid secret path"},
		{"provider", func(s *TaskSecret) { s.Provider = "a/b" }, "invalid provider name"},
		{"engine without role", func(s *TaskSecret) { s.Path = ""; s.Engine = "pg" }, "needs both engine and role"},
		{"role without engine", func(s *TaskSecret) { s.Path = ""; s.Role = "ro" }, "needs both engine and role"},
		{"engine with path", func(s *TaskSecret) { s.Engine, s.Role = "pg", "ro" }, "has no path"},
		{"engine with version", func(s *TaskSecret) { s.Path, s.Engine, s.Role, s.Version = "", "pg", "ro", 2 }, "has no versions"},
		{"engine name", func(s *TaskSecret) { s.Path, s.Engine, s.Role = "", "p g", "ro" }, "invalid engine name"},
		{"no delivery", func(s *TaskSecret) { s.Files = nil; s.Env = nil }, "file or env block"},
		{"outside secrets", func(s *TaskSecret) { s.Files[0].Destination = "local/db.env" }, "must be below secrets/"},
		{"escape", func(s *TaskSecret) { s.Files[0].Destination = "secrets/../local/x" }, "clean relative path"},
		{"absolute", func(s *TaskSecret) { s.Files[0].Destination = "/secrets/x" }, "clean relative path"},
		{"dir itself", func(s *TaskSecret) { s.Files[0].Destination = "secrets/" }, "clean relative path"},
		{"format", func(s *TaskSecret) { s.Files[0].Format = "yaml" }, "invalid secret file format"},
		{"raw item", func(s *TaskSecret) { s.Files[0].Format = "raw:" }, "needs an item"},
		{"template", func(s *TaskSecret) { s.Files[0].Format = "template" }, "requires a template"},
		{"template format", func(s *TaskSecret) { s.Files[0].Template = "{{ .a }}" }, "requires format template"},
		{"env name", func(s *TaskSecret) { s.Env = map[string]string{"1X": "a"} }, "invalid environment variable"},
		{"env prefix", func(s *TaskSecret) { s.Env = map[string]string{"NORCA_X": "a"} }, "reserved"},
		{"env item", func(s *TaskSecret) { s.Env = map[string]string{"X": ""} }, "needs an item"},
		{"change mode", func(s *TaskSecret) { s.ChangeMode = "reload" }, "invalid change_mode"},
		{"signal", func(s *TaskSecret) { s.ChangeMode = SecretChangeModeSignal }, "requires a change_signal"},
		{"signal mode", func(s *TaskSecret) { s.ChangeSignal = "SIGHUP" }, "requires change_mode signal"},
		{"script", func(s *TaskSecret) { s.ChangeMode = SecretChangeModeScript }, "requires a change_script"},
		{"timeout", func(s *TaskSecret) { s.Timeout = -time.Second }, "timeout must not be negative"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := testTaskSecret()
			s.Canonicalize()
			tc.modify(s)
			err := s.Validate()
			must.Error(t, err)
			must.StrContains(t, err.Error(), tc.err)
		})
	}

	for _, f := range []string{"json", "raw:password", "env"} {
		s := testTaskSecret()
		s.Files[0].Format = f
		s.Canonicalize()
		must.NoError(t, s.Validate(), must.Sprint(f))
	}
	// A dynamic secret needs no path, but a delivery block.
	s = &TaskSecret{Name: "db", Engine: "pg", Role: "app"}
	s.Canonicalize()
	must.ErrorContains(t, s.Validate(), "needs a file or env block")
	s.Env = map[string]string{"DB_PASSWORD": "password"}
	must.NoError(t, s.Validate())

	s = testTaskSecret()
	s.Files[0].Format, s.Files[0].Template = "template", "{{ .password }}"
	s.ChangeMode, s.ChangeScript = SecretChangeModeScript, &ChangeScript{Command: "/bin/reload"}
	s.Canonicalize()
	must.NoError(t, s.Validate())
}

// TestTaskSecrets_FilesOfNorca checks that a secret file can't take the place
// of a file that Norca writes for the task itself.
func TestTaskSecrets_FilesOfNorca(t *testing.T) {
	ci.Parallel(t)

	const (
		plain   = "a task"
		mtls    = "a task of a group with an mtls service"
		proxy   = "the Envoy of an mtls service"
		native  = "a Connect native task"
		sidecar = "a Connect sidecar"
	)
	tasks := map[string]func(*Task, *TaskGroup){
		plain:   func(*Task, *TaskGroup) {},
		mtls:    func(_ *Task, tg *TaskGroup) { tg.Services = []*Service{{Name: "web", MTLS: &ServiceMTLS{}}} },
		proxy:   func(task *Task, _ *TaskGroup) { task.Kind = NewTaskKind(MTLSProxyPrefix, "web") },
		native:  func(task *Task, _ *TaskGroup) { task.Kind = NewTaskKind(ConnectNativePrefix, "web") },
		sidecar: func(task *Task, _ *TaskGroup) { task.Kind = NewTaskKind(ConnectProxyPrefix, "web") },
	}
	all := []string{plain, mtls, proxy, native, sidecar}
	connect := []string{native, sidecar}

	cases := []struct {
		dest    string
		refused []string
	}{
		{"secrets/norca_token", all},
		{"secrets/vault_token", all},
		{"secrets/api.sock", all},
		{"secrets/norca_token/x", all},
		{"secrets/api.sock/a/b", all},
		{"secrets/mtls", []string{mtls}},
		{"secrets/mtls/cert.pem", []string{mtls}},
		{"secrets/envoy", []string{proxy}},
		{"secrets/envoy/bootstrap.json", []string{proxy}},
		{"secrets/si_token", connect},
		{"secrets/envoy_bootstrap.json", connect},
		{"secrets/.envoy_bootstrap.env", connect},
		{"secrets/.envoy_bootstrap.cmd", connect},
		{"secrets/consul_ca_file.pem", connect},
		{"secrets/consul_cert_file.pem", connect},
		{"secrets/consul_key_file.pem", connect},
		{"secrets/db.env", nil},
		{"secrets/norca_token.txt", nil},
		{"secrets/app/norca_token", nil},
	}
	for _, tc := range cases {
		for _, kind := range all {
			t.Run(tc.dest+" of "+kind, func(t *testing.T) {
				s := testTaskSecret()
				s.Files[0].Destination = tc.dest
				s.Canonicalize()
				task, tg := &Task{Name: "web", Secrets: []*TaskSecret{s}}, &TaskGroup{Name: "web"}
				tasks[kind](task, tg)
				err := validateTaskSecrets(task, tg)
				if slices.Contains(tc.refused, kind) {
					must.ErrorContains(t, err, "is reserved")
				} else {
					must.NoError(t, err)
				}
			})
		}
	}
}

func TestTaskSecrets_TaskValidation(t *testing.T) {
	ci.Parallel(t)

	task := &Task{Name: "web"}
	a, b := testTaskSecret(), testTaskSecret()
	b.Name = "db2"
	task.Secrets = []*TaskSecret{a, b}
	for _, s := range task.Secrets {
		s.Canonicalize()
	}
	err := validateTaskSecrets(task, nil)
	must.Error(t, err)
	must.StrContains(t, err.Error(), "the same destination")
	must.StrContains(t, err.Error(), "the same environment variable")

	b.Name = "db"
	b.Files[0].Destination = "secrets/b"
	b.Env = nil
	err = validateTaskSecrets(task, nil)
	must.StrContains(t, err.Error(), `duplicate secret "db"`)

	b.Name = "db2"
	task.Templates = []*Template{{DestPath: "secrets/b"}}
	must.StrContains(t, validateTaskSecrets(task, nil).Error(), "destination of a template")
	task.Templates = nil
	must.NoError(t, validateTaskSecrets(task, nil))

	task.SecretAccess = []*SecretAccess{{Path: "jobs/${job}/${task}/*"}}
	must.NoError(t, validateTaskSecrets(task, nil))
	task.SecretAccess = []*SecretAccess{{Path: "jobs/${foo}"}}
	must.Error(t, validateTaskSecrets(task, nil))

	must.NoError(t, validateSecretAccess([]*SecretAccess{{Path: "jobs/${job}/${group}/*"}}, false))
	must.Error(t, validateSecretAccess([]*SecretAccess{{Path: "jobs/${task}"}}, false))
	must.Error(t, validateSecretAccess([]*SecretAccess{{Path: "/jobs"}}, false))

	must.NoError(t, (&SecretsConfig{DefaultProvider: "bao"}).Validate())
	must.Error(t, (&SecretsConfig{DefaultProvider: "b a o"}).Validate())
}

// The files that Norca writes into the secrets directory are not for a
// template either: whoever writes last would win.
func TestValidateTaskSecrets_TemplateDestinations(t *testing.T) {
	ci.Parallel(t)

	for _, dest := range []string{
		"secrets/norca_token", "/secrets/norca_token", "secrets//norca_token", "local/../secrets/vault_token",
		"secrets/api.sock", "secrets/api.sock/x",
		"${NORCA_SECRETS_DIR}/norca_token", "${NORCA_TASK_DIR}/../secrets/norca_token",
	} {
		task := &Task{Name: "web", Templates: []*Template{{DestPath: dest}}}
		must.ErrorContains(t, validateTaskSecrets(task, nil), "is reserved", must.Sprint(dest))
	}
	for _, dest := range []string{
		"secrets/app.conf", "secrets/conf/norca_token", "local/norca_token", "local/secrets/norca_token",
		"secrets/mtls/ca.pem", "secrets/${NORCA_ALLOC_INDEX}", "${NORCA_SECRETS_DIR}/app.conf", "${env[\"x\"]}/norca_token",
	} {
		task := &Task{Name: "web", Templates: []*Template{{DestPath: dest}}}
		must.NoError(t, validateTaskSecrets(task, nil), must.Sprint(dest))
	}
}

func TestTaskSecret_CopyEqual(t *testing.T) {
	ci.Parallel(t)

	s := testTaskSecret()
	s.ChangeScript = &ChangeScript{Command: "x", Args: []string{"a"}}
	c := s.Copy()
	must.True(t, s.Equal(c))
	c.Env["X"] = "y"
	must.False(t, s.Equal(c))
	c = s.Copy()
	c.Files[0].Format = "json"
	must.False(t, s.Equal(c))
	c = s.Copy()
	c.ChangeScript.Args[0] = "b"
	must.False(t, s.Equal(c))
	must.Eq(t, "a", s.ChangeScript.Args[0])

	task := &Task{Secrets: []*TaskSecret{s}, SecretAccess: []*SecretAccess{{Path: "a/*"}}}
	tc := task.Copy()
	must.True(t, TaskSecretsEqual(task.Secrets, tc.Secrets))
	tc.SecretAccess[0].Path = "b"
	must.Eq(t, "a/*", task.SecretAccess[0].Path)

	tg := &TaskGroup{Secrets: &SecretsConfig{DefaultProvider: "x"}, SecretAccess: []*SecretAccess{{Path: "a"}}}
	tgc := tg.Copy()
	tgc.Secrets.DefaultProvider = "y"
	tgc.SecretAccess[0].Path = "b"
	must.Eq(t, "x", tg.Secrets.DefaultProvider)
	must.Eq(t, "a", tg.SecretAccess[0].Path)

	j := &Job{Secrets: &SecretsConfig{DefaultProvider: "x"}}
	jc := j.Copy()
	jc.Secrets.DefaultProvider = "y"
	must.Eq(t, "x", j.Secrets.DefaultProvider)
}

func TestSecretAccess_PatternsAndGrants(t *testing.T) {
	ci.Parallel(t)

	job := &Job{ID: "web", TaskGroups: []*TaskGroup{{
		Name:         "api",
		SecretAccess: []*SecretAccess{{Path: "jobs/${job}/*"}},
		Tasks: []*Task{
			{Name: "server", SecretAccess: []*SecretAccess{{Path: "jobs/${job}/${group}/${task}"}}},
			{Name: "sidecar"},
		},
	}}}
	must.Eq(t, []string{"jobs/web/*", "jobs/web/api/server"}, SecretAccessPatterns(job, "api", "server"))
	must.Eq(t, []string{"jobs/web/*"}, SecretAccessPatterns(job, "api", "sidecar"))
	must.Nil(t, SecretAccessPatterns(job, "other", "x"))

	grants := job.SecretAccessGrants()
	must.Len(t, 2, grants)
	must.Eq(t, SecretAccessGrant{Group: "api", Pattern: "jobs/web/*"}, grants[0])
	must.Eq(t, SecretAccessGrant{Group: "api", Task: "server", Pattern: "jobs/web/api/server"}, grants[1])

	// Children of dispatched and periodic jobs use the parent's ID.
	child := job.Copy()
	child.ID, child.ParentID = "web/dispatch-123", "web"
	must.Eq(t, []string{"jobs/web/*"}, SecretAccessPatterns(child, "api", "sidecar"))
	must.True(t, job.UsesSecretDelivery())
	must.False(t, (&Job{TaskGroups: []*TaskGroup{{Tasks: []*Task{{}}}}}).UsesSecretDelivery())
}

func TestJob_SecretRefsAndDefaults(t *testing.T) {
	ci.Parallel(t)

	s := testTaskSecret()
	s.Canonicalize()
	job := &Job{
		ID:      "web",
		Secrets: &SecretsConfig{NamespaceDefaultProvider: "bao"},
		TaskGroups: []*TaskGroup{{
			Name: "api",
			Tasks: []*Task{{
				Name:    "server",
				Secrets: []*TaskSecret{s},
				Templates: []*Template{{EmbeddedTmpl: `{{ with norcaSecret "aws:prod/key" }}{{ .key }}{{ end }}
{{ nomadSecret "jobs/${job}/x" }}`}},
			}},
		}},
	}
	refs := job.SecretRefs()
	must.Len(t, 3, refs)
	must.Eq(t, &SecretRef{Group: "api", Task: "server", Source: "secret", Name: "db", DefaultProvider: "bao",
		Path: "jobs/web/db", FileFormat: "env", Env: []string{"DB_PASSWORD"}}, refs[0])
	must.Eq(t, "aws", refs[1].Provider)
	must.Eq(t, "prod/key", refs[1].Path)
	must.Eq(t, "", refs[2].Provider)
	must.Eq(t, "jobs/web/x", refs[2].Path)

	must.Eq(t, "bao", job.SecretDefaultProvider(job.TaskGroups[0]))
	job.Secrets.DefaultProvider = "vault"
	must.Eq(t, "vault", job.SecretDefaultProvider(job.TaskGroups[0]))
	job.TaskGroups[0].Secrets = &SecretsConfig{DefaultProvider: "norca"}
	must.Eq(t, "norca", job.SecretDefaultProvider(job.TaskGroups[0]))

	p, path := ParseSecretRef("bao:kv/data/db")
	must.Eq(t, "bao", p)
	must.Eq(t, "kv/data/db", path)
	p, path = ParseSecretRef("app/db")
	must.Eq(t, "", p)
	must.Eq(t, "app/db", path)
}

// TestJob_SecretRefs_EveryFileFormat checks that a rule on the format of a file
// or on the environment sees every way a secret, or its fallback, is delivered.
func TestJob_SecretRefs_EveryFileFormat(t *testing.T) {
	ci.Parallel(t)

	files := func(formats ...string) []*TaskSecretFile {
		out := []*TaskSecretFile{nil}
		for _, f := range formats {
			out = append(out, &TaskSecretFile{Format: f})
		}
		return out
	}
	job := &Job{ID: "web", TaskGroups: []*TaskGroup{{Name: "api", Tasks: []*Task{{Name: "server", Secrets: []*TaskSecret{
		{Name: "two", Path: "a", Files: files("json", "env", "json")},
		{Name: "variables", Path: "b", Env: map[string]string{"X": "x"}},
		{Name: "dynamic", Engine: "pg", Role: "app", Fallback: "c", Files: files("env"), Env: map[string]string{"Y": "y"}},
	}}}}}}

	var got []string
	for _, r := range job.SecretRefs() {
		got = append(got, strings.Join([]string{r.Name, r.Path, r.FileFormat, strings.Join(r.Env, ",")}, " "))
	}
	must.Eq(t, []string{
		"two a json ",
		"two a env ",
		"variables b  X",
		"dynamic  env Y",
		"dynamic c env Y",
	}, got)
}

func TestJobDiff_Secrets(t *testing.T) {
	ci.Parallel(t)

	newJob := func() *Job {
		s := testTaskSecret()
		s.Canonicalize()
		return &Job{
			ID:      "web",
			Secrets: &SecretsConfig{DefaultProvider: "norca"},
			TaskGroups: []*TaskGroup{{
				Name:         "api",
				SecretAccess: []*SecretAccess{{Path: "jobs/${job}/*"}},
				Tasks:        []*Task{{Name: "server", Secrets: []*TaskSecret{s}}},
			}},
		}
	}
	old, next := newJob(), newJob()
	d, err := old.Diff(next, false)
	must.NoError(t, err)
	must.Eq(t, DiffTypeNone, d.Type)

	next.Secrets.DefaultProvider = "bao"
	next.TaskGroups[0].SecretAccess[0].Path = "jobs/other/*"
	sec := next.TaskGroups[0].Tasks[0].Secrets[0]
	sec.Path = "jobs/${job}/db2"
	sec.Env["DB_USER"] = "username"
	sec.Files[0].Format = "json"
	next.TaskGroups[0].Tasks[0].Secrets = append(next.TaskGroups[0].Tasks[0].Secrets,
		&TaskSecret{Name: "cert", Path: "certs/web", Files: []*TaskSecretFile{{Destination: "secrets/cert.pem", Format: "raw:cert"}}})

	d, err = old.Diff(next, false)
	must.NoError(t, err)
	must.Eq(t, DiffTypeEdited, d.Type)
	out := d.GoString()
	for _, want := range []string{`"DefaultProvider"`, `"bao"`, "SecretAccess", "jobs/other/*",
		`"Path"`, "db2", "Env[DB_USER]", `"Format"`, `"json"`, "cert.pem"} {
		must.StrContains(t, out, want)
	}
	must.False(t, strings.Contains(out, "password\" => \"password"))

	// The default provider and secret blocks need new allocations.
	must.False(t, TaskSecretsEqual(old.TaskGroups[0].Tasks[0].Secrets, next.TaskGroups[0].Tasks[0].Secrets))
}

func TestTaskSecret_DynamicOptions(t *testing.T) {
	ci.Parallel(t)

	base := func() *TaskSecret {
		return &TaskSecret{Name: "db", Engine: "pg", Role: "app", Timeout: time.Minute, ChangeMode: SecretChangeModeRestart,
			Fallback: "app/db", Params: map[string]string{"cn": "a"},
			Files: []*TaskSecretFile{
				{Destination: "secrets/a", Format: "raw:cert"},
				{Destination: "secrets/b", Format: "raw:key"},
			}}
	}
	must.NoError(t, base().Validate())

	for name, tc := range map[string]struct {
		change func(*TaskSecret)
		want   string
	}{
		"params of a static secret":   {func(s *TaskSecret) { s.Engine, s.Role, s.Fallback, s.Path = "", "", "", "a/b" }, "params are for dynamic"},
		"fallback of a static secret": {func(s *TaskSecret) { s.Engine, s.Role, s.Params, s.Path = "", "", nil, "a/b" }, "fallback is for dynamic"},
		"fallback without delivery":   {func(s *TaskSecret) { s.Files = nil }, "needs a file or env block"},
		"recover without fallback":    {func(s *TaskSecret) { s.Fallback, s.FallbackRecover = "", "signal" }, "needs a fallback"},
		"interval without recover":    {func(s *TaskSecret) { s.FallbackRecoverInterval = time.Minute }, "needs fallback_recover"},
		"short interval":              {func(s *TaskSecret) { s.FallbackRecover, s.FallbackRecoverInterval = "signal", time.Millisecond }, "at least 1s"},
		"unknown recover":             {func(s *TaskSecret) { s.FallbackRecover = "soon" }, "invalid fallback_recover"},
		"bad fallback path":           {func(s *TaskSecret) { s.Fallback = "../x" }, "fallback:"},
		"file without destination":    {func(s *TaskSecret) { s.Files[1].Destination = "" }, "requires a destination"},
	} {
		t.Run(name, func(t *testing.T) {
			s := base()
			tc.change(s)
			must.ErrorContains(t, s.Validate(), tc.want)
		})
	}

	// Two files of one block may not share a destination.
	task := &Task{Secrets: []*TaskSecret{base()}}
	task.Secrets[0].Files[1].Destination = "secrets/a"
	must.ErrorContains(t, validateTaskSecrets(task, nil), "the same destination")

	copied := base().Copy()
	must.True(t, copied.Equal(base()))
	copied.Files[0].Destination = "secrets/c"
	must.False(t, copied.Equal(base()))
}
