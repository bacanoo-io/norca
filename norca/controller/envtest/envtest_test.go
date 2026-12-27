// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package envtest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/shoenig/test/must"
)

// fakeAgent makes the test program stand for an agent that does not start.
const fakeAgent = "ENVTEST_FAKE_AGENT"

func TestMain(m *testing.M) {
	if os.Getenv(fakeAgent) != "" {
		fmt.Println("the port is in use")
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// A failed start leaves nothing behind, also when the log is to be kept: nobody
// gets its path. The error has its end.
func TestStart_FailureLeavesNoDirectory(t *testing.T) {
	bin, err := os.Executable()
	must.NoError(t, err)
	tmp := t.TempDir()
	t.Setenv(fakeAgent, "1")
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)

	_, err = Start(t.Context(), Options{Binary: bin, KeepLog: true})
	must.ErrorContains(t, err, "the port is in use")
	left, err := os.ReadDir(tmp)
	must.NoError(t, err)
	must.SliceEmpty(t, left)
}

// The settings of the developer for another cluster do not reach the test
// agent.
func TestClientConfig_NotFromTheEnvironment(t *testing.T) {
	for _, name := range []string{"ADDR", "REGION", "NAMESPACE", "HTTP_AUTH", "CACERT", "CAPATH",
		"CLIENT_CERT", "CLIENT_KEY", "TLS_SERVER_NAME", "TOKEN"} {
		t.Setenv(api.EnvPrefix+name, "/of/the/developer")
	}
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()

	client, err := newClient(srv.URL)
	must.NoError(t, err)
	_, _, err = client.Jobs().List(nil)
	must.NoError(t, err)
	must.Eq(t, "", got.URL.RawQuery)
	must.Eq(t, "", got.Header.Get("Authorization"))
	must.Eq(t, "", got.Header.Get("X-Nomad-Token"))

	// The same holds for the CLI with the environment of the developer.
	env := os.Environ()
	env = append(env, (&Agent{Address: srv.URL}).Env()...)
	cmd := exec.Command("env")
	cmd.Env = env
	out, err := cmd.Output()
	must.NoError(t, err)
	must.StrContains(t, string(out), "NORCA_ADDR="+srv.URL+"\n")
	must.StrNotContains(t, string(out), "/of/the/developer")
}

// testWithDeadline is a test that "go test" ends at a time.
type testWithDeadline struct {
	testing.TB
	at time.Time
}

func (t testWithDeadline) Deadline() (time.Time, bool) { return t.at, !t.at.IsZero() }

// The timer of the agent runs in the test program, so it has to fire before "go
// test" ends that program.
func TestLifetime_EndsBeforeTheTest(t *testing.T) {
	must.Eq(t, time.Hour, lifetime(testWithDeadline{TB: t}, time.Hour))
	must.Eq(t, time.Minute, lifetime(testWithDeadline{t, time.Now().Add(time.Hour)}, time.Minute))
	got := lifetime(testWithDeadline{t, time.Now().Add(10 * time.Minute)}, 30*time.Minute)
	must.Less(t, 10*time.Minute, got)
	must.Greater(t, 9*time.Minute, got)
	must.Positive(t, lifetime(testWithDeadline{t, time.Now().Add(-time.Minute)}, time.Hour))
}
