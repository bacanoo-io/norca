// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"
	"github.com/bacanoo-io/norca/rigger/runref"
)

// lookupNamespace is the namespace of the release and of the service
// reference of the tests of lookups.
const lookupNamespace = "shop"

// A task template looks up the services of the namespace of its job: a
// service reference of that namespace is written there, one of another
// namespace is refused, naming it (design service-lookups 6). The namespace
// of a job without one is that of the release.
func TestJobDecoder_TemplateLookupNamespace(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		namespace string // of the job
		err       string
	}{
		{name: "the namespace of the release"},
		{name: "the namespace of the job", namespace: lookupNamespace},
		{
			name: "another namespace", namespace: appsNamespace,
			err: `service_addresses(): the service_ref names namespace "shop"; a namespace other than the job's is for a job attribute`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			namespace := ""
			if tt.namespace != "" {
				namespace = "  namespace = \"" + tt.namespace + "\"\n"
			}

			s := spec(t, "job \"web\" {\n"+namespace+"  group \"web\" {\n    task \"web\" {\n      driver = \"docker\"\n\n"+
				"      template {\n        destination = \"local/env\"\n        data        = \"HOSTS=${rt}\"\n"+
				"      }\n    }\n  }\n}\n")
			rigger := s.EvalContext.Variables["rigger"].AsValueMap()
			rigger["namespace"] = cty.StringVal(lookupNamespace)
			s.EvalContext.Variables["rigger"] = cty.ObjectVal(rigger)
			s.EvalContext.Variables["rt"] = cty.StringVal(runref.Part{
				Kind: runref.KindServices, Name: "db", Namespace: lookupNamespace, RefNamespace: true,
			}.String())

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

			if got := *job.TaskGroups[0].Tasks[0].Templates[0].EmbeddedTmpl; !strings.Contains(got, `range nomadService "db"`) {
				t.Errorf("template data = %q, want the lookup of db", got)
			}
		})
	}
}
