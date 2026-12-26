// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/shoenig/test/must"
)

// laughs is a job file whose last local has 10^n characters.
func laughs(n int) string {
	var b strings.Builder
	b.WriteString("locals {\n  a0 = \"x\"\n")
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "  a%d = \"%s\"\n", i, strings.Repeat(fmt.Sprintf("${local.a%d}", i-1), 10))
	}
	b.WriteString("}\njob \"j\" {}\n")
	return b.String()
}

// A job file or a file of external services that takes too much ends its own
// request, and nothing else: the agent answers the next one.
func TestHTTP_ParseTooMuch(t *testing.T) {
	ci.Parallel(t)

	nested := func(n int) string { return strings.Repeat("(", n) + "1" + strings.Repeat(")", n) }
	lists := func(n int) string { return strings.Repeat("[", n) + strings.Repeat("]", n) }

	httpTest(t, nil, func(s *TestAgent) {
		c := s.Client()

		// Which limit a file meets first depends on the system.
		limit := regexp.MustCompile("400.*(nested too deep|needs more than 512 MiB|takes longer than 10s)")

		for _, tc := range []struct {
			name string
			req  *api.JobsParseRequest
		}{
			{"nesting", &api.JobsParseRequest{JobHCL: "locals { a = " + nested(1_000_000) + " }\njob \"j\" {}"}},
			{"nesting of JSON", &api.JobsParseRequest{JobHCL: `{"job":{"j":{"meta":` + lists(1_000_000) + `}}}`}},
			{"nesting of HCL 1", &api.JobsParseRequest{JobHCL: `job "j" { a = ` + lists(3_000_000) + " }", HCLv1: true}},
			{"nesting of the variables", &api.JobsParseRequest{JobHCL: `job "j" {}`, Variables: "a = " + nested(1_000_000)}},
			{"memory", &api.JobsParseRequest{JobHCL: laughs(10)}},
			{"time", &api.JobsParseRequest{JobHCL: `job "j" { region = "${1e300000000}" }`}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := c.Jobs().ParseHCLOpts(tc.req)
				must.Error(t, err)
				must.RegexMatch(t, limit, err.Error())
			})
		}

		t.Run("external services", func(t *testing.T) {
			_, err := c.Services().ParseExternal(&api.ExternalServiceParseRequest{
				Text: `external_service "a" { address = ` + nested(1_000_000) + " }"}, nil)
			must.Error(t, err)
			must.RegexMatch(t, limit, err.Error())
		})

		t.Run("size", func(t *testing.T) {
			_, err := c.Jobs().ParseHCLOpts(&api.JobsParseRequest{JobHCL: strings.Repeat("#", 9<<20)})
			must.ErrorContains(t, err, "413")
		})

		job, err := c.Jobs().ParseHCL(mock.HCL(), true)
		must.NoError(t, err)
		must.Eq(t, "my-job", *job.Name)
	})
}

// The answer is the one of the parser: the errors of the file, and the job with
// numbers as the file has them.
func TestHTTP_ParseAnswer(t *testing.T) {
	ci.Parallel(t)

	httpTest(t, nil, func(s *TestAgent) {
		_, err := s.Client().Jobs().ParseHCL(`job "j" { nothing = 1 }`, false)
		must.ErrorContains(t, err, "Failed to parse job: input.hcl:1,11-18: Unsupported argument")

		for _, query := range []string{"", "?pretty"} {
			body := encodeReq(api.JobsParseRequest{JobHCL: `job "j" {
  group "g" {
    task "t" {
      driver = "d"
      config {
        big  = 9007199254740991
        text = "<a> & b"
      }
    }
  }
}`})
			req, err := http.NewRequest(http.MethodPost, "/v1/jobs/parse"+query, body)
			must.NoError(t, err)
			resp := httptest.NewRecorder()
			s.Server.mux.ServeHTTP(resp, req)
			must.Eq(t, http.StatusOK, resp.Code)
			must.Eq(t, "application/json", resp.Header().Get("Content-Type"))
			must.StrContains(t, resp.Body.String(), "9007199254740991")
			must.StrContains(t, resp.Body.String(), "<a> & b")
			must.Eq(t, query != "", strings.HasSuffix(resp.Body.String(), "\n"))
		}
	})
}

// A job file as large as the servers keep by default (job_max_source_size) is
// parsed.
func TestHTTP_ParseLargeJob(t *testing.T) {
	ci.Parallel(t)

	for _, hcl1 := range []bool{false, true} {
		var file strings.Builder
		file.WriteString("job \"j\" {\n")
		groups := 0
		for ; file.Len() < 1<<20; groups++ {
			fmt.Fprintf(&file, "  group \"g%d\" {\n    count = 2\n    task \"t\" {\n      driver = \"docker\"\n"+
				"      config {\n        image = \"redis:7\"\n        args = [\"-a\", \"${NOMAD_ALLOC_ID}\"]\n      }\n"+
				"      env {\n        A = \"b\"\n      }\n      resources {\n        cpu = 100\n        memory = 64\n      }\n    }\n  }\n", groups)
		}
		file.WriteString("}\n")

		httpTest(t, nil, func(s *TestAgent) {
			start := time.Now()
			job, err := s.Client().Jobs().ParseHCLOpts(&api.JobsParseRequest{JobHCL: file.String(), HCLv1: hcl1})
			must.NoError(t, err)
			must.Len(t, groups, job.TaskGroups)
			t.Logf("HCL 1 %v: %d groups, %d bytes in %s", hcl1, groups, file.Len(), time.Since(start))
		})
	}
}

// The limits come from the configuration of the agent, and the error names the
// setting of the one that a file is past.
func TestHTTP_ParseLimits(t *testing.T) {
	ci.Parallel(t)

	httpTest(t, func(c *Config) {
		c.Limits.ParseMaxMemory = "64MiB"
		c.Limits.ParseMaxTime = "2s"
		c.Limits.ParseMaxConcurrent = pointer.Of(1)
		c.Limits.ParseMaxRequestSize = "4KiB"
	}, func(s *TestAgent) {
		must.Eq(t, 1, cap(s.Server.specs.slots))

		for file, want := range map[string]string{
			laughs(8):                 "400 (the file needs more than 64 MiB of memory (limits.parse_max_memory of the agent configuration))",
			strings.Repeat("#", 4096): "413 (the request is larger than 4.0 KiB (limits.parse_max_request_size of the agent configuration))",
			`job "j" { region = "${bcrypt("x", 20)}" }`: "400 (the file takes longer than 2s to parse (limits.parse_max_time of the agent configuration))",
		} {
			_, err := s.Client().Jobs().ParseHCL(file, false)
			must.ErrorContains(t, err, want)
		}

		_, err := s.Client().Jobs().ParseHCL(`job "j" {}`, false)
		must.NoError(t, err)
	})
}

// A request waits for its turn, and gives up when its client does.
func TestSpecParser_Turn(t *testing.T) {
	ci.Parallel(t)

	p, err := newSpecParser(config.Limits{ParseMaxConcurrent: pointer.Of(1)})
	must.NoError(t, err)
	p.slots <- struct{}{}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/jobs/parse", nil)
	must.NoError(t, err)
	in := &specRequest{Job: &api.JobsParseRequest{JobHCL: `job "j" {}`}}
	must.ErrorContains(t, p.parse(httptest.NewRecorder(), req, in), "too many files")

	<-p.slots
	must.NoError(t, p.parse(httptest.NewRecorder(), req.WithContext(t.Context()), in))
	must.Eq(t, 0, len(p.slots))
}

// The limits are in the limits block of a configuration file.
func TestConfig_ParseLimits(t *testing.T) {
	ci.Parallel(t)

	path := filepath.Join(t.TempDir(), "agent.hcl")
	must.NoError(t, os.WriteFile(path, []byte(`limits {
  parse_max_memory       = "1GiB"
  parse_max_time         = "30s"
  parse_max_concurrent   = 8
  parse_max_request_size = "16MiB"
}`), 0o600))
	file, err := ParseConfigFile(path)
	must.NoError(t, err)

	got, err := DefaultConfig().Merge(file).Limits.Parse()
	must.NoError(t, err)
	must.Eq(t, config.ParseLimits{Memory: 1 << 30, Time: 30 * time.Second, Concurrent: 8, RequestSize: 16 << 20}, got)
}
