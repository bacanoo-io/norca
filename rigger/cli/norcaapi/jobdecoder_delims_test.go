// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi_test

import (
	"encoding/json"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/zclconf/go-cty/cty"

	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"
	"github.com/bacanoo-io/norca/rigger/runref"
)

// A runtime reference in the data of a template is written with the
// delimiters of that template: with {{ }} in a template of [[ ]] the task
// reads the reference as text (review 2026-11-28 R44).
func TestJobDecoder_TemplateDelimiters(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		delims   string
		expected string
	}{
		{name: "the default", expected: `DIR={{ env "NORCA_ALLOC_DIR" }}`},
		{name: "delimiters of its own", delims: "        left_delimiter  = \"[[\"\n        right_delimiter = \"]]\"\n", expected: `DIR=[[ env "NORCA_ALLOC_DIR" ]]`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := spec(t, "job \"web\" {\n  group \"web\" {\n    task \"web\" {\n      driver = \"docker\"\n\n"+
				"      template {\n        destination = \"local/env\"\n        data        = \"DIR=${rt}\"\n"+tt.delims+
				"      }\n    }\n  }\n}\n")
			s.EvalContext.Variables["rt"] = cty.StringVal(runref.Part{Kind: runref.KindEnv, Name: "NORCA_ALLOC_DIR"}.String())

			decoded, diags := norcaapi.JobDecoder{}.DecodeJob(t.Context(), s)
			if diags.HasErrors() {
				t.Fatal(diags)
			}

			var job api.Job
			if err := json.Unmarshal(decoded.Spec, &job); err != nil {
				t.Fatal(err)
			}

			if got := *job.TaskGroups[0].Tasks[0].Templates[0].EmbeddedTmpl; got != tt.expected {
				t.Errorf("template data = %q, want %q", got, tt.expected)
			}
		})
	}
}
