// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package admission

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/shoenig/test/must"
)

func TestApplyJSONPatch(t *testing.T) {
	ci.Parallel(t)

	doc := `{"a":{"b":1,"c":[1,2,3]},"d":"x","big":12345678901234567}`
	cases := []struct {
		name  string
		patch string
		want  string
		err   bool
	}{
		{"add member", `[{"op":"add","path":"/a/e","value":{"x":true}}]`,
			`{"a":{"b":1,"c":[1,2,3],"e":{"x":true}},"big":12345678901234567,"d":"x"}`, false},
		{"add array end", `[{"op":"add","path":"/a/c/-","value":4}]`,
			`{"a":{"b":1,"c":[1,2,3,4]},"big":12345678901234567,"d":"x"}`, false},
		{"insert array", `[{"op":"add","path":"/a/c/0","value":0}]`,
			`{"a":{"b":1,"c":[0,1,2,3]},"big":12345678901234567,"d":"x"}`, false},
		{"remove", `[{"op":"remove","path":"/a/c/1"},{"op":"remove","path":"/d"}]`,
			`{"a":{"b":1,"c":[1,3]},"big":12345678901234567}`, false},
		{"replace", `[{"op":"replace","path":"/d","value":"y"}]`,
			`{"a":{"b":1,"c":[1,2,3]},"big":12345678901234567,"d":"y"}`, false},
		{"move", `[{"op":"move","from":"/d","path":"/a/d"}]`,
			`{"a":{"b":1,"c":[1,2,3],"d":"x"},"big":12345678901234567}`, false},
		{"copy", `[{"op":"copy","from":"/a/c","path":"/e"},{"op":"add","path":"/e/-","value":9}]`,
			`{"a":{"b":1,"c":[1,2,3]},"big":12345678901234567,"d":"x","e":[1,2,3,9]}`, false},
		{"test ok", `[{"op":"test","path":"/a/b","value":1.0}]`,
			`{"a":{"b":1,"c":[1,2,3]},"big":12345678901234567,"d":"x"}`, false},
		{"escaped pointer", `[{"op":"add","path":"/a~1b~0c","value":1}]`,
			`{"a":{"b":1,"c":[1,2,3]},"a/b~c":1,"big":12345678901234567,"d":"x"}`, false},
		{"add null", `[{"op":"add","path":"/a/e","value":null}]`,
			`{"a":{"b":1,"c":[1,2,3],"e":null},"big":12345678901234567,"d":"x"}`, false},
		{"replace with null", `[{"op":"replace","path":"/d","value":null}]`,
			`{"a":{"b":1,"c":[1,2,3]},"big":12345678901234567,"d":null}`, false},
		{"test null ok", `[{"op":"add","path":"/n","value":null},{"op":"test","path":"/n","value":null}]`,
			`{"a":{"b":1,"c":[1,2,3]},"big":12345678901234567,"d":"x","n":null}`, false},
		{"test null fails", `[{"op":"test","path":"/d","value":null}]`, "", true},
		{"add without value", `[{"op":"add","path":"/a/e"}]`, "", true},
		{"test fails", `[{"op":"test","path":"/d","value":"z"}]`, "", true},
		{"replace missing", `[{"op":"replace","path":"/nope","value":1}]`, "", true},
		{"remove missing", `[{"op":"remove","path":"/a/c/7"}]`, "", true},
		{"bad op", `[{"op":"merge","path":"/d","value":1}]`, "", true},
		{"move into child", `[{"op":"move","from":"/a","path":"/a/x"}]`, "", true},
		{"not array", `{"op":"add"}`, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := ApplyJSONPatch([]byte(doc), []byte(tc.patch))
			if tc.err {
				must.Error(t, err)
				return
			}
			must.NoError(t, err)
			must.EqJSON(t, tc.want, string(out))
		})
	}
}

// A patch can copy a value into itself, so a few operations can ask for more
// than all memory.
func TestApplyJSONPatch_CopyLimit(t *testing.T) {
	ci.Parallel(t)

	patch := func(n int, from, path string) []byte {
		ops := make([]patchOperation, n)
		for i := range ops {
			ops[i] = patchOperation{Op: "copy", From: from, Path: strings.ReplaceAll(path, "N", strconv.Itoa(i))}
		}
		raw, err := json.Marshal(ops)
		must.NoError(t, err)
		return raw
	}

	_, err := ApplyJSONPatch([]byte(`{"a":{"x":"0123456789"}}`), patch(24, "/a", "/a/N"))
	must.ErrorContains(t, err, "copies more than")
	large := `{"a":{"x":"` + strings.Repeat("0", 1<<20) + `"}}`
	_, err = ApplyJSONPatch([]byte(large), patch(1000, "/a", "/b"))
	must.ErrorContains(t, err, "copies more than")

	out, err := ApplyJSONPatch([]byte(large), patch(10, "/a", "/bN"))
	must.NoError(t, err)
	must.Greater(t, 11<<20, len(out))
}

func TestEncodeDecodeJob(t *testing.T) {
	ci.Parallel(t)

	job := mock.Job()
	job.VaultToken = "secret-vault"
	job.ConsulToken = "secret-consul"

	raw, err := EncodeJob(job)
	must.NoError(t, err)
	must.StrNotContains(t, string(raw), "secret-vault")
	must.StrNotContains(t, string(raw), "secret-consul")
	must.Eq(t, "secret-vault", job.VaultToken, must.Sprint("original job must not be modified"))

	out, err := DecodeJob(raw)
	must.NoError(t, err)
	must.Eq(t, job.ID, out.ID)
	must.Eq(t, job.TaskGroups[0].Tasks[0].Resources.CPU, out.TaskGroups[0].Tasks[0].Resources.CPU)
	must.Eq(t, job.Meta, out.Meta)

	v, err := JobValue(raw)
	must.NoError(t, err)
	m := v.(map[string]any)
	must.Eq(t, any(int64(job.Priority)), m["Priority"])
}

func testPolicy(name, action string, exprs ...string) *structs.AdmissionPolicy {
	p := &structs.AdmissionPolicy{Name: name, Action: action, ModifyIndex: 10}
	for _, e := range exprs {
		p.Rules = append(p.Rules, &structs.AdmissionPolicyRule{Expression: e, Message: "violated: " + e})
	}
	return p
}

func TestPolicyEngine_Compile(t *testing.T) {
	ci.Parallel(t)

	e, err := NewPolicyEngine()
	must.NoError(t, err)

	must.NoError(t, e.Compile(testPolicy("ok", "deny",
		`job.TaskGroups.all(g, g.Count <= 10)`,
		`request.operation in ['register', 'plan']`,
		`!job.TaskGroups.exists(g, g.Tasks.exists(t, t.Driver == 'docker' && has(t.Config.privileged) && t.Config.privileged))`,
	)))

	// syntax error
	must.ErrorContains(t, e.Compile(testPolicy("bad", "deny", `job.ID ==`)), "rule 0")
	// undeclared variable
	must.ErrorContains(t, e.Compile(testPolicy("bad", "deny", `true`, `jobs.ID == 'x'`)), "rule 1")
	// non-bool result
	must.ErrorContains(t, e.Compile(testPolicy("bad", "deny", `'a string'`)), "bool")
}

func TestPolicyEngine_Evaluate(t *testing.T) {
	ci.Parallel(t)

	e, err := NewPolicyEngine()
	must.NoError(t, err)

	job := mock.Job()
	job.TaskGroups[0].Tasks[0].Driver = "docker"
	job.TaskGroups[0].Tasks[0].Config = map[string]any{"image": "redis", "privileged": true}
	raw, err := EncodeJob(job)
	must.NoError(t, err)
	jobVal, err := JobValue(raw)
	must.NoError(t, err)
	req := map[string]any{"operation": "register", "namespace": "default"}

	privileged := `!job.TaskGroups.exists(g, g.Tasks.exists(t, t.Driver == 'docker' && has(t.Config.privileged) && t.Config.privileged))`

	// preemptible can be read whether the job sets it or not
	for _, tc := range []struct {
		value *bool
		found int
	}{{nil, 0}, {pointer.Of(true), 0}, {pointer.Of(false), 1}} {
		other := job.Copy()
		other.TaskGroups[0].Preemptible = tc.value
		other.Canonicalize()
		raw, err := EncodeJob(other)
		must.NoError(t, err)
		val, err := JobValue(raw)
		must.NoError(t, err)
		must.Len(t, tc.found, e.Evaluate(context.Background(), []*structs.AdmissionPolicy{
			testPolicy("protected", "deny", `job.TaskGroups.all(g, g.Preemptible) || job.Priority >= 70`)}, val, req))
		// Only one namespace may set it
		one := testPolicy("one", "deny", `request.namespace == 'training' || job.TaskGroups.all(g, g.Preemptible)`)
		must.Len(t, tc.found, e.Evaluate(context.Background(), []*structs.AdmissionPolicy{one}, val, req))
		must.Len(t, 0, e.Evaluate(context.Background(), []*structs.AdmissionPolicy{one}, val, map[string]any{"operation": "register", "namespace": "training"}))
	}

	// violated deny rule
	v := e.Evaluate(context.Background(), []*structs.AdmissionPolicy{testPolicy("p1", "deny", privileged)}, jobVal, req)
	must.Len(t, 1, v)
	must.Eq(t, "p1", v[0].Policy)
	must.Eq(t, "deny", v[0].Action)
	must.StrContains(t, v[0].Message, "violated")

	// satisfied rules, integer comparison and request variable
	v = e.Evaluate(context.Background(), []*structs.AdmissionPolicy{
		testPolicy("p2", "deny", `job.TaskGroups[0].Count == 10`, `job.Priority > 10.5`, `request.operation == 'register'`),
	}, jobVal, req)
	must.Len(t, 0, v)

	// runtime error fails closed
	v = e.Evaluate(context.Background(), []*structs.AdmissionPolicy{testPolicy("p3", "warn", `job.NoSuchField == 1`)}, jobVal, req)
	must.Len(t, 1, v)
	must.StrContains(t, v[0].Message, "failed to evaluate")
	must.Eq(t, "warn", v[0].Action)

	// the compiled program is cached for its rules
	p := testPolicy("p4", "deny", `true`)
	must.Len(t, 0, e.Evaluate(context.Background(), []*structs.AdmissionPolicy{p}, jobVal, req))
	p2 := testPolicy("p4", "deny", `false`)
	p2.ModifyIndex = 11
	must.Len(t, 1, e.Evaluate(context.Background(), []*structs.AdmissionPolicy{p2}, jobVal, req))

	// another state can have other rules under the same name and index
	p3 := testPolicy("p4", "deny", `true`)
	p3.ModifyIndex = p2.ModifyIndex
	must.Len(t, 0, e.Evaluate(context.Background(), []*structs.AdmissionPolicy{p3}, jobVal, req))
	p3 = testPolicy("p4", "deny", `true`, `false`)
	p3.ModifyIndex = p2.ModifyIndex
	must.Len(t, 1, e.Evaluate(context.Background(), []*structs.AdmissionPolicy{p3}, jobVal, req))

	e.Prune(map[string]struct{}{"p4": {}})
	e.lock.Lock()
	must.MapLen(t, 1, e.cache)
	e.lock.Unlock()
}

func webhookConfig(name, url string) *config.AdmissionWebhookConfig {
	cfg := &config.AdmissionConfig{Webhooks: []*config.AdmissionWebhookConfig{{Name: name, URL: url}}}
	cfg.Canonicalize()
	return cfg.Webhooks[0]
}

func TestWebhook_Review(t *testing.T) {
	ci.Parallel(t)

	var got Review
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		must.Eq(t, http.MethodPost, r.Method)
		must.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		_ = json.NewEncoder(w).Encode(Review{
			APIVersion: ReviewAPIVersion,
			Kind:       ReviewKind,
			Response: &ReviewResponse{
				UID:      got.Request.UID,
				Allowed:  true,
				Warnings: []string{"careful"},
				Patch:    json.RawMessage(`[{"op":"add","path":"/Meta/team","value":"a"}]`),
			},
		})
	}))
	defer srv.Close()

	w, err := NewWebhook(webhookConfig("hook", srv.URL))
	must.NoError(t, err)
	defer w.Close()

	job := mock.Job()
	raw, err := EncodeJob(job)
	must.NoError(t, err)

	resp, err := w.Review(context.Background(), &ReviewRequest{
		UID: "123", Operation: structs.AdmissionOperationPlan, DryRun: true,
		Namespace: job.Namespace, User: &ReviewUser{Name: "alice"}, Job: raw,
	})
	must.NoError(t, err)
	must.True(t, resp.Allowed)
	must.Eq(t, []string{"careful"}, resp.Warnings)
	patch, err := resp.PatchOperations()
	must.NoError(t, err)
	must.NotNil(t, patch)

	must.Eq(t, ReviewKind, got.Kind)
	must.Eq(t, "123", got.Request.UID)
	must.Eq(t, "plan", got.Request.Operation)
	must.True(t, got.Request.DryRun)
	must.Eq(t, "alice", got.Request.User.Name)
	must.StrContains(t, string(got.Request.Job), job.ID)
}

func TestWebhook_ReviewErrors(t *testing.T) {
	ci.Parallel(t)

	handler := func(fn func(w http.ResponseWriter, req *Review)) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var review Review
			_ = json.NewDecoder(r.Body).Decode(&review)
			fn(w, &review)
		}))
	}

	cases := map[string]func(w http.ResponseWriter, req *Review){
		"status": func(w http.ResponseWriter, _ *Review) {
			w.WriteHeader(http.StatusInternalServerError)
		},
		"bad json": func(w http.ResponseWriter, _ *Review) {
			_, _ = w.Write([]byte("nope"))
		},
		"missing response": func(w http.ResponseWriter, _ *Review) {
			_, _ = w.Write([]byte(`{"kind":"AdmissionReview"}`))
		},
		"uid mismatch": func(w http.ResponseWriter, _ *Review) {
			_ = json.NewEncoder(w).Encode(Review{Response: &ReviewResponse{UID: "other", Allowed: true}})
		},
		"redirect": func(w http.ResponseWriter, _ *Review) {
			w.Header().Set("Location", "http://example.invalid/")
			w.WriteHeader(http.StatusTemporaryRedirect)
		},
		"timeout": func(w http.ResponseWriter, req *Review) {
			time.Sleep(500 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(Review{Response: &ReviewResponse{UID: req.Request.UID, Allowed: true}})
		},
	}
	for name, fn := range cases {
		t.Run(name, func(t *testing.T) {
			srv := handler(fn)
			defer srv.Close()

			cfg := webhookConfig("hook", srv.URL)
			cfg.Timeout = 100 * time.Millisecond
			w, err := NewWebhook(cfg)
			must.NoError(t, err)

			_, err = w.Review(context.Background(), &ReviewRequest{UID: "1", Job: json.RawMessage(`{}`)})
			must.Error(t, err)
		})
	}
}

// The error of a failed call never names the URL of the webhook: a token as
// its user name and the values of its query are credentials, and the error
// is shown to whoever submits the reviewed job.
func TestWebhook_ReviewErrors_NoURL(t *testing.T) {
	ci.Parallel(t)

	withCredentials := func(t *testing.T, raw string) string {
		u, err := url.Parse(raw)
		must.NoError(t, err)
		u.User = url.UserPassword("SECRETTOKEN", "SECRETPASS")
		u.Path = "/hook"
		u.RawQuery = "api_key=SECRETVALUE&SECRETBARE"
		return u.String()
	}
	review := func(t *testing.T, rawURL string) error {
		cfg := webhookConfig("hook", rawURL)
		cfg.Timeout = 100 * time.Millisecond
		w, err := NewWebhook(cfg)
		must.NoError(t, err)
		_, err = w.Review(context.Background(), &ReviewRequest{UID: "1", Job: json.RawMessage(`{}`)})
		must.Error(t, err)
		must.StrNotContains(t, err.Error(), "SECRET")
		must.StrNotContains(t, err.Error(), "/hook")
		return err
	}

	t.Run("unreachable", func(t *testing.T) {
		dead := httptest.NewServer(http.NotFoundHandler())
		deadURL := dead.URL
		dead.Close()

		err := review(t, withCredentials(t, deadURL))
		must.StrContains(t, err.Error(), "connect")
	})

	t.Run("timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			time.Sleep(500 * time.Millisecond)
		}))
		defer srv.Close()

		err := review(t, withCredentials(t, srv.URL))
		must.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("token as the user name", func(t *testing.T) {
		review(t, "http://SECRETTOKEN@127.0.0.1:1/hook")
	})

	t.Run("invalid URL", func(t *testing.T) {
		review(t, "http://SECRETTOKEN@127.0.0.1:1/hook\x7f?api_key=SECRETVALUE")
	})
}

func TestWebhook_TLS(t *testing.T) {
	ci.Parallel(t)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var review Review
		_ = json.NewDecoder(r.Body).Decode(&review)
		_ = json.NewEncoder(w).Encode(Review{Response: &ReviewResponse{UID: review.Request.UID, Allowed: true}})
	}))
	defer srv.Close()

	req := &ReviewRequest{UID: "1", Job: json.RawMessage(`{}`)}

	// Without the CA the server certificate is not trusted.
	w, err := NewWebhook(webhookConfig("hook", srv.URL))
	must.NoError(t, err)
	_, err = w.Review(context.Background(), req)
	must.Error(t, err)

	// With the CA file it is.
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	must.NoError(t, os.WriteFile(caFile, certPEM, 0o600))

	cfg := webhookConfig("hook", srv.URL)
	cfg.CAFile = caFile
	w, err = NewWebhook(cfg)
	must.NoError(t, err)
	resp, err := w.Review(context.Background(), req)
	must.NoError(t, err)
	must.True(t, resp.Allowed)

	// An invalid CA file is a configuration error.
	cfg.CAFile = filepath.Join(t.TempDir(), "missing.pem")
	_, err = NewWebhook(cfg)
	must.Error(t, err)
}

func TestWebhook_AppliesTo(t *testing.T) {
	ci.Parallel(t)

	cfg := webhookConfig("hook", "http://127.0.0.1:1")
	w, err := NewWebhook(cfg)
	must.NoError(t, err)
	must.True(t, w.AppliesTo("default"))

	cfg.Namespaces = []string{"prod", "team-*"}
	cfg.ExcludeNamespaces = []string{"team-admission"}
	must.True(t, w.AppliesTo("prod"))
	must.True(t, w.AppliesTo("team-a"))
	must.False(t, w.AppliesTo("team-admission"))
	must.False(t, w.AppliesTo("default"))
}

func TestReviewResponse_PatchOperations(t *testing.T) {
	ci.Parallel(t)

	p, err := (&ReviewResponse{}).PatchOperations()
	must.NoError(t, err)
	must.Nil(t, p)

	p, err = (&ReviewResponse{Patch: json.RawMessage(`[]`)}).PatchOperations()
	must.NoError(t, err)
	must.Nil(t, p)

	// base64 encoded, Kubernetes style
	encoded := base64.StdEncoding.EncodeToString([]byte(`[{"op":"remove","path":"/a"}]`))
	p, err = (&ReviewResponse{Patch: json.RawMessage(`"` + encoded + `"`)}).PatchOperations()
	must.NoError(t, err)
	must.Eq(t, `[{"op":"remove","path":"/a"}]`, string(p))

	_, err = (&ReviewResponse{Patch: json.RawMessage(`{"op":"add"}`)}).PatchOperations()
	must.Error(t, err)
}

// The message of a violation goes into events, so it does not have the values
// that an expression failed on. The error has them.
func TestPolicyEngine_MessageWithoutValues(t *testing.T) {
	ci.Parallel(t)

	engine, err := NewPolicyEngine()
	must.NoError(t, err)
	variable := &VariableInput{Path: "p", Items: map[string]string{"token": "c4n4ry("}}
	for _, tc := range []struct{ expr, reason string }{
		{`timestamp(variable.items.token) > timestamp("2020-01-01T00:00:00Z")`, ""},
		{`duration(variable.items.token) > duration("1s")`, ""},
		{`int(variable.items.token) > 5`, ""},
		{`"abc".matches(variable.items.token)`, ""},
		{`{"dev": true}[variable.items.token]`, "no such key"},
		{`variable.items.other == ""`, "no such key"},
		{`variable.items.token`, "did not evaluate to a bool"},
		{`variable.items > 5`, "no such overload"},
		{`lists.range(900000).sort().size() > 5`, "cost limit"},
	} {
		violations := engine.EvaluateVariable(context.Background(), []*structs.AdmissionPolicy{{Name: "p",
			Rules: []*structs.AdmissionPolicyRule{{Expression: tc.expr}}}}, variable.Value("set"), nil, nil)
		must.Len(t, 1, violations, must.Sprint(tc.expr))
		must.StrNotContains(t, violations[0].Message, "c4n4ry")
		must.StrContains(t, violations[0].Message, `admission policy "p" rule 0`)
		must.StrContains(t, violations[0].Message, tc.reason)
	}

	violations := engine.Evaluate(context.Background(), []*structs.AdmissionPolicy{{Name: "p",
		Rules: []*structs.AdmissionPolicyRule{{Expression: `int(job.Name) > 5`}}}}, map[string]any{"Name": "web"}, nil)
	must.Len(t, 1, violations)
	must.ErrorContains(t, violations[0], "type conversion error from 'string' to 'int'")
}

// A slow policy uses up its own time, not that of the others.
func TestPolicyEngine_TimeOfEachPolicy(t *testing.T) {
	ci.Parallel(t)

	engine, err := NewPolicyEngine()
	must.NoError(t, err)
	rule := func(expr string) []*structs.AdmissionPolicyRule {
		return []*structs.AdmissionPolicyRule{{Expression: expr}}
	}
	big := func() map[string]any {
		m := map[string]any{}
		for i := range 50_000 {
			m[strconv.Itoa(i)] = i
		}
		return map[string]any{"m": m}
	}
	job := map[string]any{"a": big(), "b": big(), "list": []any{1, 2}}
	slow := rule(`lists.range(10000).all(x, job.a == job.b)`)
	good := &structs.AdmissionPolicy{Name: "good", Action: "deny", Rules: rule(`job.list == [1, 2] && job.list.all(x, x > 0)`)}

	violations := engine.Evaluate(context.Background(), []*structs.AdmissionPolicy{
		{Name: "slow", Action: "warn", Rules: slow}, good}, job, nil)
	must.Len(t, 1, violations)
	must.Eq(t, "slow", violations[0].Policy)
	must.StrContains(t, violations[0].Message, "took longer than")

	// The time of all has an end too: what is not evaluated is not met, and the
	// message names the policy that is slow.
	policies := []*structs.AdmissionPolicy{}
	for range 4 {
		policies = append(policies, &structs.AdmissionPolicy{Name: "slow", Action: "warn", Rules: slow})
	}
	start := time.Now()
	violations = engine.Evaluate(context.Background(), append(policies, good), job, nil)
	must.Less(t, celEvalTimeoutAll+3*time.Second, time.Since(start))
	must.Len(t, 5, violations)
	must.Eq(t, "good", violations[4].Policy)
	must.StrContains(t, violations[4].Message, `"slow"`)
}
