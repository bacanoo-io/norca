// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskenv

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	hcl "github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/gohcl"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/shoenig/test/must"
)

func TestMTLSEnvoyImage(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, "docker.io/envoyproxy/envoy:"+DefaultMTLSEnvoyTag, MTLSEnvoyImage(nil))
	must.Eq(t, "mirror.local:5000/envoyproxy/envoy:v1.39.5@sha256:abc", MTLSEnvoyImage(map[string]string{
		"meta." + structs.MTLSEnvoyRegistryMeta: "mirror.local:5000/",
		"meta." + structs.MTLSEnvoyTagMeta:      "v1.39.5",
		"meta." + structs.MTLSEnvoyDigestMeta:   "sha256:abc",
	}))
	must.Eq(t, "envoy@sha256:abc", MTLSEnvoyImage(map[string]string{
		"meta." + structs.MTLSEnvoyRegistryMeta:   "",
		"meta." + structs.MTLSEnvoyRepositoryMeta: "envoy",
		"meta." + structs.MTLSEnvoyTagMeta:        "",
		"meta." + structs.MTLSEnvoyDigestMeta:     "sha256:abc",
	}))
	must.Eq(t, "custom/envoy:1", MTLSEnvoyImage(map[string]string{
		"meta." + structs.MTLSEnvoyImageMeta:    "custom/envoy:1",
		"meta." + structs.MTLSEnvoyRegistryMeta: "ignored",
	}))

	must.Eq(t, "info", MTLSEnvoyLogLevel(nil))
	must.Eq(t, "info", MTLSEnvoyLogLevel(map[string]string{"meta." + structs.MTLSEnvoyLogLevelMeta: ""}))
	must.Eq(t, "debug", MTLSEnvoyLogLevel(map[string]string{"meta." + structs.MTLSEnvoyLogLevelMeta: "debug"}))
}

// TestBuilder_MTLSEnvoyMetaDefaults asserts that a task that is not an
// injected Envoy task interpolates the Envoy image and log level meta to the
// client defaults when the node does not set them, and to the node meta when
// it does: in the task environment, in strings replaced with the task
// environment (task configuration, templates) and in HCL2 evaluation.
func TestBuilder_MTLSEnvoyMetaDefaults(t *testing.T) {
	ci.Parallel(t)

	const (
		imageRef    = "${meta." + structs.MTLSEnvoyImageMeta + "}"
		logLevelRef = "${meta." + structs.MTLSEnvoyLogLevelMeta + "}"
	)
	cases := []struct {
		name         string
		meta         map[string]string
		wantImage    string
		wantLogLevel string
	}{
		{
			name:         "defaults",
			wantImage:    "docker.io/envoyproxy/envoy:" + DefaultMTLSEnvoyTag,
			wantLogLevel: "info",
		},
		{
			name: "image and log level set",
			meta: map[string]string{
				structs.MTLSEnvoyImageMeta:    "mirror.local/envoy:custom",
				structs.MTLSEnvoyTagMeta:      "ignored",
				structs.MTLSEnvoyLogLevelMeta: "debug",
			},
			wantImage:    "mirror.local/envoy:custom",
			wantLogLevel: "debug",
		},
		{
			name:         "only the tag set",
			meta:         map[string]string{structs.MTLSEnvoyTagMeta: "v1.2.3"},
			wantImage:    "docker.io/envoyproxy/envoy:v1.2.3",
			wantLogLevel: "info",
		},
		{
			name: "empty image and log level",
			meta: map[string]string{
				structs.MTLSEnvoyImageMeta:    "",
				structs.MTLSEnvoyLogLevelMeta: "",
			},
			wantImage:    "docker.io/envoyproxy/envoy:" + DefaultMTLSEnvoyTag,
			wantLogLevel: "info",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := mock.Node()
			n.Meta = tc.meta
			a := mock.Alloc()
			task := a.Job.TaskGroups[0].Tasks[0]
			task.Env = map[string]string{"ENVOY_IMAGE": imageRef, "ENVOY_LOG_LEVEL": logLevelRef}
			env := NewBuilder(n, a, task, "global").Build()

			must.Eq(t, tc.wantImage, env.EnvMap["ENVOY_IMAGE"])
			must.Eq(t, tc.wantLogLevel, env.EnvMap["ENVOY_LOG_LEVEL"])
			must.Eq(t, tc.wantImage+" -l "+tc.wantLogLevel, env.ReplaceEnv(imageRef+" -l "+logLevelRef))
			must.Eq(t, tc.wantImage, env.replaceEnvClient(imageRef))

			values, errs, err := env.AllValues()
			must.NoError(t, err)
			must.MapEmpty(t, errs)
			for ref, want := range map[string]string{imageRef: tc.wantImage, logLevelRef: tc.wantLogLevel} {
				expr, diags := hclsyntax.ParseTemplate([]byte(ref), "test.hcl", hcl.Pos{Line: 1, Column: 1})
				must.False(t, diags.HasErrors())
				var out string
				diags = gohcl.DecodeExpression(expr, &hcl.EvalContext{Variables: values}, &out)
				must.False(t, diags.HasErrors(), must.Sprint(diags))
				must.Eq(t, want, out)
			}
		})
	}
}
