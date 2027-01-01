// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/testutil"
	rigger "github.com/bacanoo-io/norca/rigger"
)

// /v1/rigger/stack/check through the client: a stack never applied is
// sent as new; once applied it is unchanged with the same package and
// values, and sent with others; a stack of a namespace the token may not
// plan is sent without a reason; a check of more than 1000 stacks is
// refused; a destroyed stack is new again.
func TestHTTP_RiggerStackCheck(t *testing.T) {
	ci.Parallel(t)

	eng, err := rigger.New()
	must.NoError(t, err)

	st, diags := eng.LoadStack(t.Context(), stackOpFiles, "s")
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	pkg, diags := st.Package()
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	httpACLTest(t, nil, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		shop := api.RiggerStackCheck{Stack: "shop", PackageDigest: pkg.Digest(), ValuesHash: api.RiggerValuesHash("", nil)}

		check := func(stacks ...api.RiggerStackCheck) []api.RiggerStackCheckResult {
			t.Helper()

			results, err := client.Rigger().StackCheck(stacks, nil)
			must.NoError(t, err)
			must.Len(t, len(stacks), results)

			return results
		}

		// The leader creates the global registry after its election. That
		// changes the evaluation once, so a stack that was applied before
		// is to be sent again.
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			_, _, err := client.Rigger().Registry(api.RiggerGlobalRegistry, nil)

			return err
		}), wait.Timeout(30*time.Second), wait.Gap(50*time.Millisecond)))

		// The kinds of Rigger are registered by the leader after its
		// election.
		req := &api.RiggerStackRequest{Files: pkg.Archive}

		var started *api.RiggerOperation

		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			var err error
			started, _, err = client.Rigger().StackApply(req, nil)

			return err
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

		op := waitOperation(t, client, started.Name)
		must.Eq(t, "Succeeded", op.Status.Phase, must.Sprint(op.Status.Error))
		must.Eq(t, pkg.Digest(), op.Spec.FilesDigest, must.Sprint("the servers digest a package as the client does"))

		other := shop
		other.Stack = "cart"

		changed := shop
		changed.ValuesHash = api.RiggerValuesHash("size = 2\n", nil)

		must.Eq(t, []api.RiggerStackCheckResult{
			{Namespace: "default", Stack: "shop", Answer: api.RiggerCheckUnchanged},
			{Namespace: "default", Stack: "cart", Answer: api.RiggerCheckSend, Reason: api.RiggerCheckReasonNew},
			{Namespace: "default", Stack: "shop", Answer: api.RiggerCheckSend, Reason: api.RiggerCheckReasonValues},
		}, check(shop, other, changed))

		// A token that may apply in default only.
		applier := mock.CreatePolicyAndToken(t, s.Agent.Server().State(), 1600, "check-applier",
			`namespace "default" { object "rigger.norca.io/Release" { capabilities = ["read", "write"] } }`)
		client.SetSecretID(applier.SecretID)

		elsewhere := shop
		elsewhere.Namespace = "apps"

		must.Eq(t, []api.RiggerStackCheckResult{
			{Namespace: "default", Stack: "shop", Answer: api.RiggerCheckUnchanged},
			{Namespace: "apps", Stack: "shop", Answer: api.RiggerCheckSend},
		}, check(shop, elsewhere))

		client.SetSecretID(s.RootToken.SecretID)

		many := make([]api.RiggerStackCheck, api.RiggerStackCheckMax+1)
		for i := range many {
			many[i] = api.RiggerStackCheck{Stack: fmt.Sprintf("s%d", i)}
		}

		_, err := client.Rigger().StackCheck(many, nil)
		must.ErrorContains(t, err, "a check holds at most 1000 stacks; send several")
		must.ErrorContains(t, err, "400")

		destroy, _, err := client.Rigger().StackDestroy(req, nil)
		must.NoError(t, err)

		op = waitOperation(t, client, destroy.Name)
		must.Eq(t, "Succeeded", op.Status.Phase, must.Sprint(op.Status.Error))

		must.Eq(t, []api.RiggerStackCheckResult{
			{Namespace: "default", Stack: "shop", Answer: api.RiggerCheckSend, Reason: api.RiggerCheckReasonNew},
		}, check(shop))
	})
}

// The check is a POST or a PUT, with a body.
func TestHTTP_RiggerStackCheckRequest(t *testing.T) {
	ci.Parallel(t)

	httpTest(t, nil, func(s *TestAgent) {
		get := httptest.NewRequest(http.MethodGet, "/v1/rigger/stack/check", nil)
		_, err := s.Server.RiggerStackRequest(httptest.NewRecorder(), get)
		must.ErrorContains(t, err, ErrInvalidMethod)

		bad := httptest.NewRequest(http.MethodPost, "/v1/rigger/stack/check", strings.NewReader("{"))
		_, err = s.Server.RiggerStackRequest(httptest.NewRecorder(), bad)
		must.Error(t, err)

		code, ok := err.(HTTPCodedError)
		must.True(t, ok)
		must.Eq(t, http.StatusBadRequest, code.Code())
	})
}

// The answer of a check holds its results on the wire, through the HTTP
// server and the RPC of the agent as they are in a release. Run with -tags
// codegen_generated (the tag of the release builds and of the CI): there
// the embedded structs.QueryMeta has a generated codec, which the response
// inherited, and the answer held its index and nothing else.
func TestHTTP_RiggerStackCheckResults(t *testing.T) {
	ci.Parallel(t)

	httpTest(t, nil, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		body := `{"Stacks": [{"Stack": "shop"}, {"Namespace": "default", "Stack": "cart"}]}`

		// The kinds of Rigger are registered by the leader after its
		// election.
		var resp *http.Response

		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			r, err := http.Post(s.HTTPAddr()+"/v1/rigger/stack/check", "application/json", strings.NewReader(body))
			if err != nil {
				return err
			}

			if r.StatusCode != http.StatusOK {
				r.Body.Close()
				return fmt.Errorf("the check answered %s", r.Status)
			}

			resp = r

			return nil
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

		defer resp.Body.Close()

		var out struct {
			Results []map[string]any
		}

		must.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		must.Eq(t, []map[string]any{
			{"Namespace": "default", "Stack": "shop", "Answer": "send", "Reason": "new"},
			{"Namespace": "default", "Stack": "cart", "Answer": "send", "Reason": "new"},
		}, out.Results)
		must.NotEq(t, "", resp.Header.Get("X-Nomad-Index"))
	})
}
