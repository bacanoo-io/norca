// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/require"
)

// TestOperatorAPICommand_Paths asserts that the op api command normalizes
// various path formats to the proper full address.
func TestOperatorAPICommand_Paths(t *testing.T) {
	ci.Parallel(t)

	hits := make(chan *url.URL, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits <- r.URL
	}))
	defer ts.Close()

	// Always expect the same URL to be hit
	expected := "/v1/jobs"

	buf := bytes.NewBuffer(nil)
	ui := &cli.BasicUi{
		ErrorWriter: buf,
		Writer:      buf,
	}
	cmd := &OperatorAPICommand{Meta: Meta{Ui: ui}}

	// Assert that absolute paths are appended to the configured address
	exitCode := cmd.Run([]string{"-address=" + ts.URL, "/v1/jobs"})
	require.Zero(t, exitCode, buf.String())

	select {
	case hit := <-hits:
		require.Equal(t, expected, hit.String())
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for hit")
	}

	buf.Reset()

	// Assert that full URLs are used as-is even if an invalid address is
	// set.
	exitCode = cmd.Run([]string{"-address=ftp://127.0.0.2:1", ts.URL + "/v1/jobs"})
	require.Zero(t, exitCode, buf.String())

	select {
	case hit := <-hits:
		require.Equal(t, expected, hit.String())
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for hit")
	}

	buf.Reset()

	// Assert that URLs lacking a scheme are used even if an invalid
	// address is set.
	exitCode = cmd.Run([]string{"-address=ftp://127.0.0.2:1", ts.Listener.Addr().String() + "/v1/jobs"})
	require.Zero(t, exitCode, buf.String())

	select {
	case hit := <-hits:
		require.Equal(t, expected, hit.String())
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for hit")
	}
}

// TestOperatorAPICommand_Curl asserts that -dryrun outputs a valid curl
// command.
func TestOperatorAPICommand_Curl(t *testing.T) {
	ci.Parallel(t)

	buf := bytes.NewBuffer(nil)
	ui := &cli.BasicUi{
		ErrorWriter: buf,
		Writer:      buf,
	}
	cmd := &OperatorAPICommand{Meta: Meta{Ui: ui}}

	exitCode := cmd.Run([]string{
		"-dryrun",
		"-address=http://127.0.0.1:1",
		"-region=not even a valid region",
		`-filter=this == "that" or this != "foo"`,
		"-X", "POST",
		"-token=acl-token",
		"-H", "Some-Other-Header: ok",
		"/url",
	})
	require.Zero(t, exitCode, buf.String())

	expected := `curl \
  -X POST \
  -H 'Some-Other-Header: ok' \
  -H 'X-Nomad-Token: acl-token' \
  http://127.0.0.1:1/url?filter=this+%3D%3D+%22that%22+or+this+%21%3D+%22foo%22&region=not+even+a+valid+region
`
	require.Equal(t, expected, buf.String())
}

// TestOperatorAPICommand_CurlEnv asserts that -dryrun references the token and
// HTTP auth environment variables by the name they were set with.
func TestOperatorAPICommand_CurlEnv(t *testing.T) {
	for _, prefix := range []string{"NORCA_", "NORCA_"} {
		t.Run(prefix, func(t *testing.T) {
			for _, p := range []string{"NORCA_", "NORCA_"} {
				t.Setenv(p+"TOKEN", "")
				t.Setenv(p+"HTTP_AUTH", "")
			}
			t.Setenv(prefix+"TOKEN", "acl-token")
			t.Setenv(prefix+"HTTP_AUTH", "user:pass")

			buf := bytes.NewBuffer(nil)
			ui := &cli.BasicUi{ErrorWriter: buf, Writer: buf}
			cmd := &OperatorAPICommand{Meta: Meta{Ui: ui}}
			exitCode := cmd.Run([]string{"-dryrun", "-address=http://127.0.0.1:1", "/url"})
			require.Zero(t, exitCode, buf.String())

			expected := `curl \
  -X GET \
  -H "X-Nomad-Token: ${` + prefix + `TOKEN}" \
  -u "$` + prefix + `HTTP_AUTH" \
  http://127.0.0.1:1/url
`
			require.Equal(t, expected, buf.String())
		})
	}
}

func Test_pathToURL(t *testing.T) {
	ci.Parallel(t)

	testCases := []struct {
		name              string
		inputConfig       *api.Config
		inputPath         string
		expectedOutputURL string
	}{
		{
			name: "https address via config",
			inputConfig: &api.Config{
				Address:   "https://nomad.systems:4646",
				TLSConfig: &api.TLSConfig{},
			},
			inputPath:         "/v1/jobs",
			expectedOutputURL: "https://nomad.systems:4646/v1/jobs",
		},
		{
			name: "http address via config",
			inputConfig: &api.Config{
				Address:   "http://nomad.systems:4646",
				TLSConfig: &api.TLSConfig{},
			},
			inputPath:         "/v1/jobs",
			expectedOutputURL: "http://nomad.systems:4646/v1/jobs",
		},
		{
			name:              "https address via path",
			inputConfig:       api.DefaultConfig(),
			inputPath:         "https://nomad.systems:4646/v1/jobs",
			expectedOutputURL: "https://nomad.systems:4646/v1/jobs",
		},
		{
			name:              "http address via path",
			inputConfig:       api.DefaultConfig(),
			inputPath:         "http://nomad.systems:4646/v1/jobs",
			expectedOutputURL: "http://nomad.systems:4646/v1/jobs",
		},
		{
			name: "https inferred by tls config",
			inputConfig: &api.Config{
				Address: "http://127.0.0.1:4646",
				TLSConfig: &api.TLSConfig{
					CAPath: "/path/to/nowhere",
				},
			},
			inputPath:         "/v1/jobs",
			expectedOutputURL: "https://127.0.0.1:4646/v1/jobs",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actualOutput, err := pathToURL(tc.inputConfig, tc.inputPath)
			must.NoError(t, err)
			must.NotNil(t, actualOutput)
			must.Eq(t, actualOutput.String(), tc.expectedOutputURL)
		})
	}
}

// TestOperatorAPICommand_ContentLength tests that requests have the proper
// ContentLength set.
//
// Don't run it in parallel as it modifies the package's Stdin variable.
func TestOperatorAPICommand_ContentLength(t *testing.T) {
	contentLength := make(chan int, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentLength <- int(r.ContentLength)
	}))
	defer ts.Close()

	// Setup a temp file to act as stdin.
	input := []byte("test-input")
	fakeStdin, err := os.CreateTemp("", "fake-stdin")
	require.NoError(t, err)
	defer os.Remove(fakeStdin.Name())

	_, err = fakeStdin.Write(input)
	require.NoError(t, err)
	_, err = fakeStdin.Seek(0, 0)
	require.NoError(t, err)

	// Override the package's Stdin variable for testing.
	Stdin = fakeStdin
	defer func() { Stdin = os.Stdin }()

	// Setup command.
	buf := bytes.NewBuffer(nil)
	ui := &cli.BasicUi{
		ErrorWriter: buf,
		Writer:      buf,
	}
	cmd := &OperatorAPICommand{Meta: Meta{Ui: ui}}

	// Assert that a request has the expected content length.
	exitCode := cmd.Run([]string{"-address=" + ts.URL, "/v1/jobs"})
	require.Zero(t, exitCode, buf.String())

	select {
	case l := <-contentLength:
		require.Equal(t, len(input), l)
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for request")
	}
}

// TestOperatorAPICommand_ErrorStatus asserts that a response with an error
// status ends the command with 1 and names the status on standard error, also
// when the response has no body, and that the body still goes to standard
// output. With -verbose the status line is there already.
//
// Don't run it in parallel as it modifies os.Stdout.
func TestOperatorAPICommand_ErrorStatus(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		args     []string
		wantCode int
		wantErr  string // the whole standard error, when set
		contains string // a part of the standard error
	}{
		{name: "ok", status: 200, body: "[]", wantCode: 0},
		{name: "no content", status: 204, wantCode: 0},
		{name: "not found without a body", status: 404, wantCode: 1, wantErr: "Unexpected response code: 404 Not Found\n"},
		{name: "not found with a body", status: 404, body: "job not found", wantCode: 1, wantErr: "Unexpected response code: 404 Not Found\n"},
		{name: "forbidden", status: 403, body: "Permission denied", wantCode: 1, wantErr: "Unexpected response code: 403 Forbidden\n"},
		{name: "server error", status: 500, body: "No cluster leader", wantCode: 1, wantErr: "Unexpected response code: 500 Internal Server Error\n"},
		{name: "verbose", status: 404, body: "job not found", args: []string{"-verbose"}, wantCode: 1, contains: "< HTTP/1.1 404 Not Found\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ts.Close()

			// The command copies the body to os.Stdout, not to the Ui.
			stdout, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
			must.NoError(t, err)
			defer stdout.Close()
			orig := os.Stdout
			os.Stdout = stdout
			defer func() { os.Stdout = orig }()

			var errOut bytes.Buffer
			ui := &cli.BasicUi{ErrorWriter: &errOut, Writer: &errOut}
			cmd := &OperatorAPICommand{Meta: Meta{Ui: ui}}
			code := cmd.Run(append(tc.args, "-address="+ts.URL, "-X", "GET", "/v1/job/x"))

			must.Eq(t, tc.wantCode, code)
			body, err := os.ReadFile(stdout.Name())
			must.NoError(t, err)
			must.Eq(t, tc.body, string(body))
			if tc.contains != "" {
				must.StrContains(t, errOut.String(), tc.contains)
				must.StrNotContains(t, errOut.String(), "Unexpected response code")
			} else {
				must.Eq(t, tc.wantErr, errOut.String())
			}
		})
	}
}
