// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package jobspec2

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/require"
)

func TestParse_ConnectJob(t *testing.T) {
	t.Parallel()

	name := "./test-fixtures/connect-example.hcl"
	f, err := os.Open(name)
	must.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	job2, err := Parse(name, f)
	must.NoError(t, err)

	timeout := job2.TaskGroups[0].Services[0].Connect.SidecarService.Proxy.Upstreams[0].Config["connect_timeout_ms"]
	must.Eq(t, 9999, timeout)
}

func TestParse_VarsAndFunctions(t *testing.T) {
	t.Parallel()

	hcl := `
variables {
  region_var = "default"
}
job "example" {
  datacenters = [for s in ["dc1", "dc2"] : upper(s)]
  region      = var.region_var
}
`

	out, err := ParseWithConfig(&ParseConfig{
		Path:    "input.hcl",
		Body:    []byte(hcl),
		ArgVars: []string{"region_var=aug"},
		AllowFS: true,
	})
	require.NoError(t, err)

	require.Equal(t, []string{"DC1", "DC2"}, out.Datacenters)
	require.NotNil(t, out.Region)
	require.Equal(t, "aug", *out.Region)
}

func TestParse_VariablesDefaultsAndSet(t *testing.T) {
	t.Parallel()

	hcl := `
variables {
  region_var = "default_region"
}

variable "dc_var" {
  default = "default_dc"
}

job "example" {
  datacenters = [var.dc_var]
  region      = var.region_var
}
`

	t.Run("defaults", func(t *testing.T) {
		out, err := ParseWithConfig(&ParseConfig{
			Path:    "input.hcl",
			Body:    []byte(hcl),
			AllowFS: true,
		})
		require.NoError(t, err)

		require.Equal(t, []string{"default_dc"}, out.Datacenters)
		require.NotNil(t, out.Region)
		require.Equal(t, "default_region", *out.Region)
	})

	t.Run("set via -var args", func(t *testing.T) {
		out, err := ParseWithConfig(&ParseConfig{
			Path:    "input.hcl",
			Body:    []byte(hcl),
			ArgVars: []string{"dc_var=set_dc", "region_var=set_region"},
			AllowFS: true,
		})
		require.NoError(t, err)

		require.Equal(t, []string{"set_dc"}, out.Datacenters)
		require.NotNil(t, out.Region)
		require.Equal(t, "set_region", *out.Region)
	})

	t.Run("set via envvars", func(t *testing.T) {
		out, err := ParseWithConfig(&ParseConfig{
			Path: "input.hcl",
			Body: []byte(hcl),
			Envs: []string{
				"NORCA_VAR_dc_var=set_dc",
				"NORCA_VAR_region_var=set_region",
			},
			AllowFS: true,
		})
		require.NoError(t, err)

		require.Equal(t, []string{"set_dc"}, out.Datacenters)
		require.NotNil(t, out.Region)
		require.Equal(t, "set_region", *out.Region)
	})

	t.Run("set via var-files", func(t *testing.T) {
		varFile, err := os.CreateTemp("", "")
		require.NoError(t, err)
		defer os.Remove(varFile.Name())

		content := `dc_var = "set_dc"
	region_var = "set_region"`
		_, err = varFile.WriteString(content)
		require.NoError(t, err)

		out, err := ParseWithConfig(&ParseConfig{
			Path:     "input.hcl",
			Body:     []byte(hcl),
			VarFiles: []string{varFile.Name()},
			AllowFS:  true,
		})
		require.NoError(t, err)

		require.Equal(t, []string{"set_dc"}, out.Datacenters)
		require.NotNil(t, out.Region)
		require.Equal(t, "set_region", *out.Region)
	})

	t.Run("var-file does not exist", func(t *testing.T) {

		out, err := ParseWithConfig(&ParseConfig{
			Path:     "input.hcl",
			Body:     []byte(hcl),
			VarFiles: []string{"does-not-exist.hcl"},
			AllowFS:  true,
		})
		require.Error(t, err)
		require.Nil(t, out)
	})
}

// TestParse_UnknownVariables asserts that unknown variables are left intact for further processing
func TestParse_UnknownVariables(t *testing.T) {
	t.Parallel()

	hcl := `
variables {
  region_var = "default"
}
job "example" {
  datacenters = [for s in ["dc1", "dc2"] : upper(s)]
  region      = var.region_var
  meta {
    known_var   = "${var.region_var}"
    unknown_var = "${UNKNOWN}"
  }
}
`

	out, err := ParseWithConfig(&ParseConfig{
		Path:    "input.hcl",
		Body:    []byte(hcl),
		ArgVars: []string{"region_var=aug"},
		AllowFS: true,
	})
	require.NoError(t, err)

	meta := map[string]string{
		"known_var":   "aug",
		"unknown_var": "${UNKNOWN}",
	}

	require.Equal(t, meta, out.Meta)
}

// TestParse_UnsetVariables asserts that variables that have neither types nor
// values return early instead of panicking.
func TestParse_UnsetVariables(t *testing.T) {
	t.Parallel()

	hcl := `
variable "region_var" {}
job "example" {
  datacenters = [for s in ["dc1", "dc2"] : upper(s)]
  region      = var.region_var
}
`

	_, err := ParseWithConfig(&ParseConfig{
		Path:    "input.hcl",
		Body:    []byte(hcl),
		ArgVars: []string{},
		AllowFS: true,
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "Unset variable")
}

func TestParse_Locals(t *testing.T) {
	t.Parallel()

	hcl := `
variables {
  region_var = "default_region"
}

locals {
  # literal local
  dc = "local_dc"
  # local that depends on a variable
  region = "${var.region_var}.example"
}

job "example" {
  datacenters = [local.dc]
  region      = local.region
}
`

	t.Run("defaults", func(t *testing.T) {
		out, err := ParseWithConfig(&ParseConfig{
			Path:    "input.hcl",
			Body:    []byte(hcl),
			AllowFS: true,
		})
		require.NoError(t, err)

		require.Equal(t, []string{"local_dc"}, out.Datacenters)
		require.NotNil(t, out.Region)
		require.Equal(t, "default_region.example", *out.Region)
	})

	t.Run("set via -var argments", func(t *testing.T) {
		out, err := ParseWithConfig(&ParseConfig{
			Path:    "input.hcl",
			Body:    []byte(hcl),
			ArgVars: []string{"region_var=set_region"},
			AllowFS: true,
		})
		require.NoError(t, err)

		require.Equal(t, []string{"local_dc"}, out.Datacenters)
		require.NotNil(t, out.Region)
		require.Equal(t, "set_region.example", *out.Region)
	})
}

func TestParse_FileOperators(t *testing.T) {
	t.Parallel()

	hcl := `
job "example" {
  region      = file("parse_test.go")
}
`

	t.Run("enabled", func(t *testing.T) {
		out, err := ParseWithConfig(&ParseConfig{
			Path:    "input.hcl",
			Body:    []byte(hcl),
			ArgVars: nil,
			AllowFS: true,
		})
		require.NoError(t, err)

		expected, err := os.ReadFile("parse_test.go")
		require.NoError(t, err)

		require.NotNil(t, out.Region)
		require.Equal(t, string(expected), *out.Region)
	})

	t.Run("disabled", func(t *testing.T) {
		_, err := ParseWithConfig(&ParseConfig{
			Path:    "input.hcl",
			Body:    []byte(hcl),
			ArgVars: nil,
			AllowFS: false,
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "filesystem function disabled")
	})
}

func TestParseDynamic(t *testing.T) {
	t.Parallel()

	hcl := `
job "example" {

  dynamic "group" {
    for_each = [
      { name = "groupA", idx = 1 },
      { name = "groupB", idx = 2 },
      { name = "groupC", idx = 3 },
    ]
    labels   = [group.value.name]

    content {
      count = group.value.idx

      service {
        port = group.value.name
      }

      task "simple" {
        driver  = "raw_exec"
        config {
          command = group.value.name
        }
        meta {
          VERSION = group.value.idx
        }
        env {
          ID = format("id:%s", group.value.idx)
        }
        resources {
          cpu = group.value.idx
        }
      }
    }
  }
}
`
	out, err := ParseWithConfig(&ParseConfig{
		Path:    "input.hcl",
		Body:    []byte(hcl),
		ArgVars: nil,
		AllowFS: false,
	})
	require.NoError(t, err)

	require.Len(t, out.TaskGroups, 3)
	require.Equal(t, "groupA", *out.TaskGroups[0].Name)
	require.Equal(t, "groupB", *out.TaskGroups[1].Name)
	require.Equal(t, "groupC", *out.TaskGroups[2].Name)
	require.Equal(t, 1, *out.TaskGroups[0].Tasks[0].Resources.CPU)
	require.Equal(t, "groupA", out.TaskGroups[0].Services[0].PortLabel)

	// interpolation inside maps
	require.Equal(t, "groupA", out.TaskGroups[0].Tasks[0].Config["command"])
	require.Equal(t, "1", out.TaskGroups[0].Tasks[0].Meta["VERSION"])
	require.Equal(t, "id:1", out.TaskGroups[0].Tasks[0].Env["ID"])
	require.Equal(t, "id:2", out.TaskGroups[1].Tasks[0].Env["ID"])
	require.Equal(t, "3", out.TaskGroups[2].Tasks[0].Meta["VERSION"])
}

func TestParse_InvalidHCL(t *testing.T) {
	t.Parallel()

	t.Run("invalid body", func(t *testing.T) {
		hcl := `invalid{hcl`

		_, err := ParseWithConfig(&ParseConfig{
			Path:    "input.hcl",
			Body:    []byte(hcl),
			ArgVars: []string{},
			AllowFS: true,
		})
		require.Error(t, err)
	})

	t.Run("invalid vars file", func(t *testing.T) {
		tmp, err := os.CreateTemp("", "nomad-jobspec2-")
		require.NoError(t, err)
		defer os.Remove(tmp.Name())

		vars := `invalid{hcl`
		_, err = tmp.Write([]byte(vars))
		require.NoError(t, err)

		hcl := `
variables {
  region_var = "default"
}
job "example" {
  datacenters = [for s in ["dc1", "dc2"] : upper(s)]
  region      = var.region_var
}
`

		_, err = ParseWithConfig(&ParseConfig{
			Path:     "input.hcl",
			Body:     []byte(hcl),
			VarFiles: []string{tmp.Name()},
			ArgVars:  []string{},
			AllowFS:  true,
		})
		require.Error(t, err)
	})
}

func TestParse_InvalidScalingSyntax(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		expectedErr string
		hcl         string
	}{
		{
			"valid",
			"",
			`
job "example" {
  group "g1" {
    scaling {
      max  = 40
      type = "horizontal"
    }

    task "t1" {
      scaling "cpu" {
        max = 20
      }
      scaling "mem" {
        max = 15
      }
    }
  }
}
`,
		},
		{
			"group missing max",
			`argument "max" is required`,
			`
job "example" {
  group "g1" {
    scaling {
      #max  = 40
      type = "horizontal"
    }

    task "t1" {
      scaling "cpu" {
        max = 20
      }
      scaling "mem" {
        max = 15
      }
    }
  }
}
`,
		},
		{
			"group invalid type",
			`task group scaling policy had invalid type`,
			`
job "example" {
  group "g1" {
    scaling {
      max  = 40
      type = "invalid_type"
    }

    task "t1" {
      scaling "cpu" {
        max = 20
      }
      scaling "mem" {
        max = 15
      }
    }
  }
}
`,
		},
		{
			"task invalid label",
			`scaling policy name must be "cpu" or "mem"`,
			`
job "example" {
  group "g1" {
    scaling {
      max  = 40
      type = "horizontal"
    }

    task "t1" {
      scaling "not_cpu" {
        max = 20
      }
      scaling "mem" {
        max = 15
      }
    }
  }
}
`,
		},
		{
			"task duplicate blocks",
			`Duplicate scaling "cpu" block`,
			`
job "example" {
  group "g1" {
    scaling {
      max  = 40
      type = "horizontal"
    }

    task "t1" {
      scaling "cpu" {
        max = 20
      }
      scaling "cpu" {
        max = 15
      }
    }
  }
}
`,
		},
		{
			"task invalid type",
			`Invalid scaling policy type`,
			`
job "example" {
  group "g1" {
    scaling {
      max  = 40
      type = "horizontal"
    }

    task "t1" {
      scaling "cpu" {
        max  = 20
        type = "invalid"
      }
      scaling "mem" {
        max = 15
      }
    }
  }
}
`,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseWithConfig(&ParseConfig{
				Path:    c.name + ".hcl",
				Body:    []byte(c.hcl),
				AllowFS: false,
			})
			if c.expectedErr == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.Contains(t, err.Error(), c.expectedErr)
			}
		})
	}
}

func TestParseJob_JobWithFunctionsAndLookups(t *testing.T) {
	t.Parallel()

	hcl := `
variable "env" {
  description = "target environment for the job"
}

locals {
  environments = {
    prod    = { count = 20, dcs = ["prod-dc1", "prod-dc2"] },
    staging = { count = 3, dcs = ["dc1"] },
  }

  env = lookup(local.environments, var.env, { count = 0, dcs = [] })
}

job "job-webserver" {
  datacenters = local.env.dcs
  group "group-webserver" {
    count = local.env.count

    task "server" {
      driver = "docker"

      config {
        image = "hashicorp/http-echo"
        args  = ["-text", "Hello from ${var.env}"]
      }
    }
  }
}
`
	cases := []struct {
		env         string
		expectedJob *api.Job
	}{
		{
			"prod",
			&api.Job{
				ID:          pointerOf("job-webserver"),
				Name:        pointerOf("job-webserver"),
				Datacenters: []string{"prod-dc1", "prod-dc2"},
				TaskGroups: []*api.TaskGroup{
					{
						Name:  pointerOf("group-webserver"),
						Count: pointerOf(20),

						Tasks: []*api.Task{
							{
								Name:   "server",
								Driver: "docker",

								Config: map[string]interface{}{
									"image": "hashicorp/http-echo",
									"args":  []interface{}{"-text", "Hello from prod"},
								},
							},
						},
					},
				},
			},
		},
		{
			"staging",
			&api.Job{
				ID:          pointerOf("job-webserver"),
				Name:        pointerOf("job-webserver"),
				Datacenters: []string{"dc1"},
				TaskGroups: []*api.TaskGroup{
					{
						Name:  pointerOf("group-webserver"),
						Count: pointerOf(3),

						Tasks: []*api.Task{
							{
								Name:   "server",
								Driver: "docker",

								Config: map[string]interface{}{
									"image": "hashicorp/http-echo",
									"args":  []interface{}{"-text", "Hello from staging"},
								},
							},
						},
					},
				},
			},
		},
		{
			"unknown",
			&api.Job{
				ID:          pointerOf("job-webserver"),
				Name:        pointerOf("job-webserver"),
				Datacenters: []string{},
				TaskGroups: []*api.TaskGroup{
					{
						Name:  pointerOf("group-webserver"),
						Count: pointerOf(0),

						Tasks: []*api.Task{
							{
								Name:   "server",
								Driver: "docker",

								Config: map[string]interface{}{
									"image": "hashicorp/http-echo",
									"args":  []interface{}{"-text", "Hello from unknown"},
								},
							},
						},
					},
				},
			},
		},
	}

	for _, c := range cases {
		t.Run(c.env, func(t *testing.T) {
			found, err := ParseWithConfig(&ParseConfig{
				Path:    "example.hcl",
				Body:    []byte(hcl),
				AllowFS: false,
				ArgVars: []string{"env=" + c.env},
			})
			require.NoError(t, err)
			require.Equal(t, c.expectedJob, found)
		})
	}
}

func TestParse_TaskEnvs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		envSnippet string
		expected   map[string]string
	}{
		{
			"none",
			``,
			nil,
		},
		{
			"block",
			`
env {
  key = "value"
} `,
			map[string]string{"key": "value"},
		},
		{
			"attribute",
			`
env = {
  "key.dot"                = "val1"
  key_unquoted_without_dot = "val2"
} `,
			map[string]string{"key.dot": "val1", "key_unquoted_without_dot": "val2"},
		},
		{
			"attribute_colons",
			`env = {
  "key.dot" : "val1"
  key_unquoted_without_dot : "val2"
} `,
			map[string]string{"key.dot": "val1", "key_unquoted_without_dot": "val2"},
		},
		{
			"attribute_empty",
			`env = {}`,
			map[string]string{},
		},
		{
			"attribute_expression",
			`env = {for k in ["a", "b"]: k => "val-${k}" }`,
			map[string]string{"a": "val-a", "b": "val-b"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hcl := `
job "example" {
  group "group" {
    task "task" {
      driver = "docker"
      config {}

      ` + c.envSnippet + `
    }
  }
}`

			out, err := ParseWithConfig(&ParseConfig{
				Path: "input.hcl",
				Body: []byte(hcl),
			})
			require.NoError(t, err)

			require.Equal(t, c.expected, out.TaskGroups[0].Tasks[0].Env)
		})
	}
}

func TestParse_TaskEnvs_Multiple(t *testing.T) {
	t.Parallel()

	hcl := `
job "example" {
  group "group" {
    task "task" {
      driver = "docker"
      config {}

      env = {"a": "b"}
      env {
        c = "d"
      }
    }
  }
}`

	_, err := ParseWithConfig(&ParseConfig{
		Path: "input.hcl",
		Body: []byte(hcl),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "Duplicate env block")
}

func Test_TaskEnvs_Invalid(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		envSnippet  string
		expectedErr string
	}{
		{
			"attr: invalid expression",
			`env = { key = local.undefined_local }`,
			`does not have an attribute named "undefined_local"`,
		},
		{
			"block: invalid block expression",
			`env {
  for k in ["a", "b"]: k => k
}`,
			"Invalid block definition",
		},
		{
			"attr: not make sense",
			`env = [ "a" ]`,
			"Unsuitable value: map of string required",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hcl := `
job "example" {
  group "group" {
    task "task" {
      driver = "docker"
      config {}

      ` + c.envSnippet + `
    }
  }
}`
			_, err := ParseWithConfig(&ParseConfig{
				Path: "input.hcl",
				Body: []byte(hcl),
			})
			require.Error(t, err)
			require.Contains(t, err.Error(), c.expectedErr)
		})
	}
}

func TestParse_Meta_Alternatives(t *testing.T) {
	t.Parallel()

	hcl := ` job "example" {
  group "group" {
    task "task" {
      driver = "config"
      config {}

      meta {
        source = "task"
      }
    }

    meta {
      source = "group"

    }
  }

  meta {
    source = "job"
  }
}
`

	asBlock, err := ParseWithConfig(&ParseConfig{
		Path: "input.hcl",
		Body: []byte(hcl),
	})
	require.NoError(t, err)

	hclAsAttr := strings.ReplaceAll(hcl, "meta {", "meta = {")
	require.Equal(t, 3, strings.Count(hclAsAttr, "meta = {"))

	asAttr, err := ParseWithConfig(&ParseConfig{
		Path: "input.hcl",
		Body: []byte(hclAsAttr),
	})
	require.NoError(t, err)

	require.Equal(t, asBlock, asAttr)
	require.Equal(t, map[string]string{"source": "job"}, asBlock.Meta)
	require.Equal(t, map[string]string{"source": "group"}, asBlock.TaskGroups[0].Meta)
	require.Equal(t, map[string]string{"source": "task"}, asBlock.TaskGroups[0].Tasks[0].Meta)

}

// TestParse_UndefinedVariables asserts that values with undefined variables are left
// intact in the job representation
func TestParse_UndefinedVariables(t *testing.T) {
	t.Parallel()

	cases := []string{
		"plain",
		"foo-${BAR}",
		"foo-${attr.network.dev-us-east1-relay-vpc.external-ip.0}",
		`${env["BLAH"]}`,
		`${mixed-indexing.0[3]["FOO"].5}`,
		`with spaces ${   root.  field[  "FOO"].5  }`,
	}

	for _, c := range cases {
		t.Run(c, func(t *testing.T) {
			hcl := `job "example" {
  region = "` + c + `"
}`

			job, err := ParseWithConfig(&ParseConfig{
				Path: "input.hcl",
				Body: []byte(hcl),
			})
			require.NoError(t, err)

			require.Equal(t, c, *job.Region)
		})
	}

	t.Run("unquoted", func(t *testing.T) {
		hcl := `job "example" {
  region = meta.mytest
}`

		job, err := ParseWithConfig(&ParseConfig{
			Path: "input.hcl",
			Body: []byte(hcl),
		})
		require.NoError(t, err)

		require.Equal(t, "${meta.mytest}", *job.Region)

	})
}

// parseText parses a job file without access to files, as the servers do.
func parseText(body string) (*api.Job, error) {
	return ParseWithConfig(&ParseConfig{Path: "input.hcl", Body: []byte(body)})
}

// The text around a runtime reference stays as it is, whatever it is.
func TestParse_TextAroundARuntimeReference(t *testing.T) {
	t.Parallel()

	for source, expected := range map[string]string{
		`"{\"port\": ${NOMAD_PORT_http}}"`:              `{"port": ${NOMAD_PORT_http}}`,
		`"{\"port\": \"${NOMAD_PORT_http}\"}"`:          `{"port": "${NOMAD_PORT_http}"}`,
		`"{{ ${attr.x} }}"`:                             `{{ ${attr.x} }}`,
		`"${attr.x}}}"`:                                 `${attr.x}}}`,
		`"${attr.x} }"`:                                 `${attr.x} }`,
		`"${  attr.x }}"`:                               `${  attr.x }}`,
		`"${attr.x  } ${attr.y}} ${ attr.z}"`:           `${attr.x  } ${attr.y}} ${ attr.z}`,
		`attr.x`:                                        `${attr.x}`,
		`"${upper(attr.x)}}"`:                           `${ATTR.X}}`,
		`"${attr.x == "a" ? "b" : attr.y}}"`:            `${attr.y}}`,
		"<<EOF\n{ \"a\": { \"b\": ${attr.x} } }\nEOF\n": "{ \"a\": { \"b\": ${attr.x} } }\n",
	} {
		t.Run(source, func(t *testing.T) {
			job, err := parseText("job \"j\" {\n  region = " + source + "\n}")
			require.NoError(t, err)
			require.Equal(t, expected, *job.Region)
		})
	}
}

// In the JSON form of a job file a runtime reference is found in the text of
// the string, whose places are not those of the file after an escape.
func TestParse_RuntimeReferenceInJSON(t *testing.T) {
	t.Parallel()

	for source, expected := range map[string]string{
		`\"q\" ${attr.kernel.name} end`:                `"q" ${attr.kernel.name} end`,
		`\u00e9\n\t\\ ${attr.kernel.name}}`:            "\u00e9\n\t\\ ${attr.kernel.name}}",
		`${attr.network.a-b.external-ip.0}`:            `${attr.network.a-b.external-ip.0}`,
		`\"${env[\"BLAH\"]}\"`:                         `"${env["BLAH"]}"`,
		`${mixed-indexing.0[3][\"FOO \u00e9\"].5}`:     "${mixed-indexing.0[3][\"FOO \u00e9\"].5}",
		`${ attr.x } and ${attr.y}`:                    `${attr.x} and ${attr.y}`,
		strings.Repeat("\xff", 20) + `${attr.x}`:       strings.Repeat("\uFFFD", 20) + `${attr.x}`,
		`${attr.` + strings.Repeat(`\u0061`, 20) + `}`: `${attr.` + strings.Repeat("a", 20) + `}`,
	} {
		t.Run(source, func(t *testing.T) {
			job, err := parseText(`{"job": {"j": {"region": "` + source + `"}}}`)
			require.NoError(t, err)
			require.Equal(t, expected, *job.Region)
		})
	}

	// Two indexes after one dot are refused in both forms.
	for _, body := range []string{
		`{"job": {"j": {"region": "${attr.0.1}"}}}`,
		"job \"j\" {\n  region = \"${attr.0.1}\"\n}",
	} {
		_, err := parseText(body)
		require.ErrorContains(t, err, "Invalid legacy index syntax")
	}
}

// A mistake in the vault block of a group is an error, as in the one of a job
// or a task.
func TestParse_GroupVault(t *testing.T) {
	t.Parallel()

	group := func(blocks string) string {
		return "job \"j\" {\n  group \"g\" {\n" + blocks + "\n    task \"t\" {\n      driver = \"docker\"\n    }\n  }\n}"
	}

	job, err := parseText(group(`    vault { policies = ["a"] }`))
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, job.TaskGroups[0].Tasks[0].Vault.Policies)

	for name, tc := range map[string]struct{ blocks, message string }{
		"unknown argument": {`    vault { polcies = ["a"] }`, "polcies"},
		"wrong type":       {`    vault { policies = 5 }`, "list of string required"},
		"two blocks": {"    vault { policies = [\"a\"] }\n    vault { policies = [\"b\"] }",
			`Only one block of type "vault" is allowed`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseText(group(tc.blocks))
			require.ErrorContains(t, err, tc.message)
		})
	}
}

// The weight of an affinity is a small whole number. Another one is an error:
// cut to fit, it would be a valid weight that means something else.
func TestParse_AffinityWeight(t *testing.T) {
	t.Parallel()

	job := func(weight string) string {
		return "job \"j\" {\n  affinity {\n    attribute = \"${node.class}\"\n    value = \"a\"\n    weight = " + weight + "\n  }\n}"
	}
	for weight, expected := range map[string]int8{"-100": -100, "100": 100, "50.0": 50, `"7"`: 7} {
		j, err := parseText(job(weight))
		require.NoError(t, err, weight)
		require.Equal(t, expected, *j.Affinities[0].Weight, weight)
	}
	for _, weight := range []string{"101", "-101", "200", "300", "1.9", "-0.5", "1e30", "1/0"} {
		_, err := parseText(job(weight))
		require.Error(t, err, weight)
	}
	_, err := parseText(job("300"))
	require.ErrorContains(t, err, "input.hcl:5")
	require.ErrorContains(t, err, "whole number from -100 to 100")
}

// A null object in a list of a driver config stays null, like a null string.
func TestParse_NullInDriverConfig(t *testing.T) {
	t.Parallel()

	job, err := parseText(`
variable "x" {
  type    = object({ a = string })
  default = null
}
job "j" {
  group "g" {
    task "t" {
      driver = "docker"
      config {
        list = [var.x, { a = "b" }]
        text = [var.x == null ? null : "a"]
      }
    }
  }
}`)
	require.NoError(t, err)
	config := job.TaskGroups[0].Tasks[0].Config
	b, err := json.Marshal(config)
	require.NoError(t, err)
	require.JSONEq(t, `{"list": [null, {"a": "b"}], "text": [null]}`, string(b))
}

func TestParseServiceCheck(t *testing.T) {
	t.Parallel()

	hcl := ` job "group_service_check_script" {
  group "group" {
    service {
      name = "foo-service"
      port = "http"
      check {
        name   = "check-name"
        type   = "http"
        method = "POST"
        body   = "{\"check\":\"mem\"}"
      }
    }
  }
}
`
	parsedJob, err := ParseWithConfig(&ParseConfig{
		Path: "input.hcl",
		Body: []byte(hcl),
	})
	require.NoError(t, err)

	expectedJob := &api.Job{
		ID:   pointerOf("group_service_check_script"),
		Name: pointerOf("group_service_check_script"),
		TaskGroups: []*api.TaskGroup{
			{
				Name: pointerOf("group"),
				Services: []*api.Service{
					{
						Name:      "foo-service",
						PortLabel: "http",
						Checks: []api.ServiceCheck{
							{
								Name:   "check-name",
								Type:   "http",
								Method: "POST",
								Body:   "{\"check\":\"mem\"}",
							},
						},
					},
				},
			},
		},
	}

	require.Equal(t, expectedJob, parsedJob)
}

func TestWaitConfig(t *testing.T) {
	t.Parallel()

	hclBytes, err := os.ReadFile("test-fixtures/template-wait-config.hcl")
	require.NoError(t, err)

	job, err := ParseWithConfig(&ParseConfig{
		Path:    "test-fixtures/template-wait-config.hcl",
		Body:    hclBytes,
		AllowFS: false,
	})

	require.NoError(t, err)

	tmpl := job.TaskGroups[0].Tasks[0].Templates[0]
	require.NotNil(t, tmpl)
	require.NotNil(t, tmpl.Wait)
	require.Equal(t, 5*time.Second, *tmpl.Wait.Min)
	require.Equal(t, 60*time.Second, *tmpl.Wait.Max)
}

func TestErrMissingKey(t *testing.T) {
	t.Parallel()
	hclBytes, err := os.ReadFile("test-fixtures/template-err-missing-key.hcl")
	require.NoError(t, err)
	job, err := ParseWithConfig(&ParseConfig{
		Path:    "test-fixtures/template-err-missing-key.hcl",
		Body:    hclBytes,
		AllowFS: false,
	})
	require.NoError(t, err)
	tmpl := job.TaskGroups[0].Tasks[0].Templates[0]
	require.NotNil(t, tmpl)
	require.NotNil(t, tmpl.ErrMissingKey)
	require.True(t, *tmpl.ErrMissingKey)
}

// TestParse_MultiregionRefused checks that a job file with a multiregion block
// fails to parse and that the error names the block: a job runs in one region.
func TestParse_MultiregionRefused(t *testing.T) {
	t.Parallel()

	src := `
job "web" {
  datacenters = ["dc1"]

  multiregion {
    region "west" {
      count = 1
    }
  }

  group "web" {
    task "web" {
      driver = "docker"
    }
  }
}
`
	_, err := ParseWithConfig(&ParseConfig{
		Path:    "web.hcl",
		Body:    []byte(src),
		AllowFS: false,
	})
	must.Error(t, err)
	must.StrContains(t, err.Error(), "multiregion")
}

func TestRestartRenderTemplates(t *testing.T) {
	t.Parallel()
	hclBytes, err := os.ReadFile("test-fixtures/restart-render-templates.hcl")
	require.NoError(t, err)
	job, err := ParseWithConfig(&ParseConfig{
		Path:    "test-fixtures/restart-render-templates.hcl",
		Body:    hclBytes,
		AllowFS: false,
	})
	require.NoError(t, err)
	tg := job.TaskGroups[0]
	require.NotNil(t, tg.RestartPolicy)
	require.True(t, *tg.RestartPolicy.RenderTemplates)

	require.Nil(t, tg.Tasks[0].RestartPolicy)
	require.False(t, *tg.Tasks[1].RestartPolicy.RenderTemplates)
}

// TestParse_NullDuration asserts that a duration given as a null string
// leaves the duration unset instead of panicking.
func TestParse_NullDuration(t *testing.T) {
	t.Parallel()

	hcl := `
variable "delay" {
  type    = string
  default = null
}
job "example" {
  group "web" {
    restart {
      delay = var.delay
    }
    task "app" {
      driver = "docker"
      kill_timeout = var.delay
    }
  }
}
`

	out, err := ParseWithConfig(&ParseConfig{
		Path: "input.hcl",
		Body: []byte(hcl),
	})
	require.NoError(t, err)
	require.Nil(t, out.TaskGroups[0].RestartPolicy.Delay)
	require.Nil(t, out.TaskGroups[0].Tasks[0].KillTimeout)
}

func TestParse_ServiceAddressFamily(t *testing.T) {
	t.Parallel()

	hcl := `
job "example" {
  group "web" {
    service {
      name           = "web"
      port           = "8080"
      address_mode   = "alloc"
      address_family = "ipv6"
    }
    task "app" {
      driver = "docker"
    }
  }
}
`
	out, err := ParseWithConfig(&ParseConfig{Path: "input.hcl", Body: []byte(hcl)})
	require.NoError(t, err)
	require.Equal(t, "ipv6", out.TaskGroups[0].Services[0].AddressFamily)
}

// TestParse_DeviceMixedModels checks the mixed_models flag of a device
// request: set, and off by default.
func TestParse_DeviceMixedModels(t *testing.T) {
	t.Parallel()

	hcl := `
job "example" {
  group "g" {
    task "t" {
      driver = "docker"
      resources {
        device "nvidia/gpu" {
          count        = 3
          mixed_models = true
        }
        device "intel/fpga" {}
      }
    }
  }
}
`
	job, err := ParseWithConfig(&ParseConfig{Path: "input.hcl", Body: []byte(hcl), Strict: true})
	must.NoError(t, err)
	devices := job.TaskGroups[0].Tasks[0].Resources.Devices
	must.Len(t, 2, devices)
	must.True(t, devices[0].MixedModels)
	must.False(t, devices[1].MixedModels)
}

func TestParse_MigrateRebalance(t *testing.T) {
	t.Parallel()

	name := "../jobspec/test-fixtures/migrate-rebalance.hcl"
	f, err := os.Open(name)
	must.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	job, err := Parse(name, f)
	must.NoError(t, err)

	must.True(t, *job.Migrate.Rebalance)
	must.Nil(t, job.Migrate.RebalanceScope)

	api := job.TaskGroups[0]
	must.Eq(t, "api", *api.Name)
	must.Nil(t, api.Migrate.Rebalance)
	must.Eq(t, "datacenter", *api.Migrate.RebalanceScope)

	cache := job.TaskGroups[1]
	must.Eq(t, "cache", *cache.Name)
	must.False(t, *cache.Migrate.Rebalance)
	must.Nil(t, cache.Migrate.RebalanceScope)
}

// The short forms of the constraints mean the same as the form with an
// operator.
func TestParse_ConstraintShortForms(t *testing.T) {
	t.Parallel()
	parse := func(constraint string) (*api.Job, error) {
		return ParseWithConfig(&ParseConfig{Path: "input.hcl", Strict: true,
			Body: []byte("job \"j\" {\n  constraint {\n" + constraint + "\n  }\n}\n")})
	}
	for short, want := range map[string]*api.Constraint{
		`attribute = "${meta.tags}"
         set_contains_all = "a,b"`: {LTarget: "${meta.tags}", Operand: "set_contains_all", RTarget: "a,b"},
		`attribute = "${meta.tags}"
         set_contains_any = "a,b"`: {LTarget: "${meta.tags}", Operand: "set_contains_any", RTarget: "a,b"},
		`is_set = "${attr.driver.docker}"`:     {LTarget: "${attr.driver.docker}", Operand: "is_set"},
		`is_not_set = "${attr.driver.docker}"`: {LTarget: "${attr.driver.docker}", Operand: "is_not_set"},
	} {
		job, err := parse(short)
		require.NoError(t, err, short)
		require.Equal(t, []*api.Constraint{want}, job.Constraints, short)
	}

	// is_set takes the attribute itself. Any other text would always be set.
	for _, wrong := range []string{
		"attribute = \"${attr.driver.docker}\"\nis_set = true",
		`is_set = true`,
		`is_not_set = "attr.driver.docker"`,
	} {
		_, err := parse(wrong)
		require.ErrorContains(t, err, "the attribute itself", wrong)
	}
}

// The locals of a file are evaluated in the order in which they need each
// other, however many there are and wherever they stand.
func TestParse_LocalsInAnyOrder(t *testing.T) {
	t.Parallel()
	parse := func(locals string) (*api.Job, error) {
		return ParseWithConfig(&ParseConfig{Path: "input.hcl", Strict: true,
			Body: []byte("variable \"key\" {\n  default = \"b\"\n}\nlocals {\n" + locals + "}\njob \"j\" {\n  region = local.last\n}\n")})
	}

	t.Run("a long chain", func(t *testing.T) {
		var up, down strings.Builder
		for i := range 300 {
			fmt.Fprintf(&up, "l%d = local.l%d\n", i+1, i)
			fmt.Fprintf(&down, "l%d = local.l%d\n", 300-i, 299-i)
		}
		for _, chain := range []string{up.String(), down.String()} {
			job, err := parse(chain + "last = local.l300\nl0 = \"x\"\n")
			require.NoError(t, err)
			require.Equal(t, "x", *job.Region)
		}
	})

	t.Run("a fallback is for a value that is wrong, not for one that is late", func(t *testing.T) {
		for range 50 {
			job, err := parse("last = try(local.a, \"fallback\")\na = \"value\"\n")
			require.NoError(t, err)
			require.Equal(t, "value", *job.Region)
		}
	})

	t.Run("a name that is computed", func(t *testing.T) {
		for range 50 {
			job, err := parse("last = \"${local.found}!\"\nfound = local[var.key]\nb = local.c\nc = \"x\"\n")
			require.NoError(t, err)
			require.Equal(t, "x!", *job.Region)
		}
	})

	t.Run("a circle", func(t *testing.T) {
		for range 50 {
			_, err := parse("last = local.a\na = local.b\nb = upper(local.c)\nc = \"${local.a}\"\n")
			require.ErrorContains(t, err, "local.a -> local.b -> local.c -> local.a")
		}
	})

	t.Run("the error is that of the cause", func(t *testing.T) {
		for range 50 {
			_, err := parse("last = local.a\na = local.b\nb = local.missing\n")
			require.ErrorContains(t, err, `"missing"`)
			require.NotContains(t, err.Error(), `"b"`)
		}
	})
}

// A port below 0 is not a dynamic port: the servers refuse it as a static one.
func TestParse_NegativeStaticPort(t *testing.T) {
	t.Parallel()
	job, err := ParseWithConfig(&ParseConfig{Path: "input.hcl", Strict: true, Body: []byte(`
job "j" {
  group "g" {
    network {
      port "http" { static = -80 }
      port "any" {}
    }
  }
}`)})
	require.NoError(t, err)
	require.Equal(t, []api.Port{{Label: "http", Value: -80}}, job.TaskGroups[0].Networks[0].ReservedPorts)
	require.Equal(t, []api.Port{{Label: "any"}}, job.TaskGroups[0].Networks[0].DynamicPorts)
}

func driverConfig(config string) (map[string]interface{}, error) {
	job, err := ParseWithConfig(&ParseConfig{Path: "input.hcl", Strict: true, Body: []byte(`
job "j" {
  group "g" {
    task "t" {
      driver = "docker"
      config {
` + config + `
      }
    }
  }
}`)})
	if err != nil {
		return nil, err
	}
	return job.TaskGroups[0].Tasks[0].Config, nil
}

// An attribute and a block of the same name in the config of a driver were not
// both kept.
func TestParse_DriverConfigNameTwice(t *testing.T) {
	t.Parallel()
	for _, config := range []string{
		"labels = { a = \"1\" }\nlabels {\n b = \"2\"\n}",
		"outer {\n labels = { a = \"1\" }\n labels {\n b = \"2\"\n}\n}",
	} {
		_, err := driverConfig(config)
		require.ErrorContains(t, err, `"labels" is given as an attribute and as a block`, config)
	}
	_, err := driverConfig("labels {\n a = \"1\"\n}\nlabels {\n b = \"2\"\n}")
	require.NoError(t, err)
}

func TestParse_DriverConfigNumberTooLarge(t *testing.T) {
	t.Parallel()
	for _, number := range []string{"1e400", "-1e400"} {
		_, err := driverConfig("size = " + number)
		require.ErrorContains(t, err, "too large", number)
	}
	config, err := driverConfig("size = 1e300\nsmall = 1e-400")
	require.NoError(t, err)
	require.Equal(t, 1e300, config["size"])
}

func TestParse_JSONAfterSpace(t *testing.T) {
	t.Parallel()
	for _, space := range []string{"", " ", "\n", "\t", "\r\n  "} {
		job, err := ParseWithConfig(&ParseConfig{Path: "input.hcl", Strict: true,
			Body: []byte(space + `{"job": {"j": {"region": "x"}}}`)})
		require.NoError(t, err, "%q", space)
		require.Equal(t, "x", *job.Region)
	}
}

func TestParse_VarWithoutValue(t *testing.T) {
	t.Parallel()
	_, err := ParseWithConfig(&ParseConfig{Path: "input.hcl", Strict: true, ArgVars: []string{"region"},
		Body: []byte("variable \"region\" {\n  default = \"x\"\n}\njob \"j\" {}\n")})
	require.ErrorContains(t, err, `"region" is not of the form name=value`)
}

// A field that nothing reads is refused by its name, so that nobody relies on it.
func TestParse_FieldsWithoutEffect(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ group, field string }{
		"check advertise": {`service {
      check {
        advertise = "10.0.0.1"
      }
    }`, "advertise"},
		"logs enabled": {`task "t" {
      logs {
        enabled = false
      }
    }`, "enabled"},
		"logs enabled of a sidecar": {`service {
      connect {
        sidecar_service {}
        sidecar_task {
          logs {
            enabled = false
          }
        }
      }
    }`, "enabled"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseWithConfig(&ParseConfig{Path: "input.hcl", Strict: true,
				Body: []byte("job \"j\" {\n  group \"g\" {\n    " + tc.group + "\n  }\n}\n")})
			must.ErrorContains(t, err, `An argument named "`+tc.field+`" is not expected here`)
		})
	}
}
