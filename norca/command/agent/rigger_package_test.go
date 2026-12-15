// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/testutil"
	rigger "github.com/bacanoo-io/norca/rigger"
)

// packageArchive is the package of the loaded stack st, as the servers take
// a stack sent as files.
func packageArchive(st *rigger.Stack) ([]byte, error) {
	pkg, diags := st.Package()
	if diags.HasErrors() {
		return nil, diags
	}

	return pkg.Archive, nil
}

// riggerDiagFiles is a stack whose module has an error the servers find
// when they evaluate it: the third line of its job adds the name of the
// release to a number.
var riggerDiagFiles = fstest.MapFS{
	"s/stack.hcl":                {Data: []byte("rigger {\n  name      = \"diag\"\n  region    = \"global\"\n  namespace = \"default\"\n}\n\nmodule \"web\" {\n  source = \"./modules/web\"\n}\n")},
	"s/modules/web/metadata.hcl": {Data: []byte("module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n")},
	"s/modules/web/main.norca.hcl": {Data: []byte("job \"main\" {\n  datacenters = [\"dc1\"]\n  priority    = 1 + rigger.release\n\n" +
		"  group \"main\" {\n    task \"main\" {\n      driver = \"mock_driver\"\n    }\n  }\n}\n")},
}

// The servers answer a stack they refuse with its diagnostics, a client
// that asks for JSON: the file of the package, the line and the summary of
// each; a client that does not gets the text alone, as before.
func TestRiggerPackage_Diagnostics(t *testing.T) {
	ci.Parallel(t)

	eng, err := rigger.New()
	must.NoError(t, err)

	st, diags := eng.LoadStack(t.Context(), riggerDiagFiles, "s")
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	files, err := packageArchive(st)
	must.NoError(t, err)

	httpACLTest(t, nil, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		req := &api.RiggerStackRequest{Files: files}

		var refused *api.RiggerError

		// The kinds of Rigger are registered by the leader after its
		// election.
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			_, _, err := client.Rigger().StackPlan(req, nil)
			if !errors.As(err, &refused) {
				return errors.New("no diagnostics yet")
			}

			return nil
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

		var resp api.UnexpectedResponseError
		must.True(t, errors.As(refused, &resp))
		must.Eq(t, http.StatusBadRequest, resp.StatusCode())
		must.StrNotContains(t, resp.Body(), "rigger diagnostics")

		must.SliceNotEmpty(t, refused.Diagnostics)

		d := refused.Diagnostics[0]
		must.Eq(t, "error", d.Severity)
		must.Eq(t, "modules/web/main.norca.hcl", d.Filename)
		must.Eq(t, 3, d.Line)
		must.StrContains(t, refused.Error(), d.Summary)

		// A client that does not ask for JSON gets the text.
		hreq := httptest.NewRequest(http.MethodPut, "/v1/rigger/stack/plan", encodeReq(req))
		setToken(hreq, s.RootToken)

		_, err = s.Server.RiggerStackRequest(httptest.NewRecorder(), hreq)

		var coded HTTPCodedError
		must.True(t, errors.As(err, &coded), must.Sprint(err))
		must.Eq(t, http.StatusBadRequest, coded.Code())
		must.StrContains(t, coded.Error(), d.Summary)
		must.False(t, strings.Contains(coded.Error(), "rigger diagnostics"), must.Sprint(coded.Error()))
	})
}
