// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package docker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	nstructs "github.com/bacanoo-io/norca/norca/norca/structs"
	tu "github.com/bacanoo-io/norca/norca/testutil"
	"github.com/stretchr/testify/require"
)

func TestDockerDriver_authFromHelper(t *testing.T) {
	testutil.DockerCompatible(t)

	dir := t.TempDir()
	helperPayload := "{\"Username\":\"hashi\",\"Secret\":\"nomad\"}"
	helperContent := []byte(fmt.Sprintf("#!/bin/sh\ncat > %s/helper-$1.out;echo '%s'", dir, helperPayload))

	helperFile := filepath.Join(dir, "docker-credential-testnomad")
	err := os.WriteFile(helperFile, helperContent, 0777)
	require.NoError(t, err)

	path := os.Getenv("PATH")
	t.Setenv("PATH", fmt.Sprintf("%s:%s", path, dir))

	authHelper := authFromHelper("testnomad")
	creds, err := authHelper("registry.local:5000/repo/image")
	require.NoError(t, err)
	require.NotNil(t, creds)
	require.Equal(t, "hashi", creds.Username)
	require.Equal(t, "nomad", creds.Password)

	if _, err := os.Stat(filepath.Join(dir, "helper-get.out")); os.IsNotExist(err) {
		t.Fatalf("Expected helper-get.out to exist")
	}
	content, err := os.ReadFile(filepath.Join(dir, "helper-get.out"))
	require.NoError(t, err)
	require.Equal(t, "registry.local:5000", string(content))
}

func TestDockerDriver_authFromHelper_NotFound(t *testing.T) {
	dir := t.TempDir()

	// a helper with no credentials for the registry, as the docker
	// credential helpers report it
	notFound := []byte("#!/bin/sh\necho 'credentials not found in native keychain'\nexit 1\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docker-credential-testnotfound"), notFound, 0777))

	failing := []byte("#!/bin/sh\necho 'boom' >&2\nexit 1\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docker-credential-testfail"), failing, 0777))

	t.Setenv("PATH", fmt.Sprintf("%s:%s", os.Getenv("PATH"), dir))

	// an IP registry avoids the DNS lookup the docker registry parser does
	creds, err := authFromHelper("testnotfound")("127.0.0.1:5000/repo/image")
	require.NoError(t, err)
	require.Nil(t, creds)

	// any other helper failure is still an error
	_, err = authFromHelper("testfail")("127.0.0.1:5000/repo/image")
	require.Error(t, err)
}

// A credential helper that hangs is ended, and the start of the task can be tried again.
func TestRunAuthHelper_Hangs(t *testing.T) {
	ci.Parallel(t)
	helper := filepath.Join(t.TempDir(), "helper")
	// The child keeps the output open after the end of the helper
	require.NoError(t, os.WriteFile(helper, []byte("#!/bin/sh\nsleep 60 &\nwait\n"), 0o755))
	start := time.Now()
	_, err := runAuthHelper(helper, "registry.local", 500*time.Millisecond)
	require.ErrorContains(t, err, "did not answer")
	require.True(t, nstructs.IsRecoverable(err))
	require.Less(t, time.Since(start), 10*time.Second)
}

// The user name "<token>" says that the secret is an identity token.
func TestDockerDriver_authFromHelper_Token(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\necho '{\"Username\":\"<token>\",\"Secret\":\"abc\"}'\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docker-credential-testtoken"), []byte(script), 0o755))
	t.Setenv("PATH", fmt.Sprintf("%s:%s", os.Getenv("PATH"), dir))
	creds, err := authFromHelper("testtoken")("127.0.0.1:5000/repo/image")
	require.NoError(t, err)
	require.Equal(t, "abc", creds.IdentityToken)
	require.Empty(t, creds.Username)
	require.Empty(t, creds.Password)
}

func TestDockerDriver_PluginConfig_PidsLimit(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)

	dh := dockerDriverHarness(t, nil)
	driver := dh.Impl().(*Driver)
	driver.config.PidsLimit = 5

	task, cfg, _ := dockerTask(t)
	require.NoError(t, task.EncodeConcreteDriverConfig(cfg))

	cfg.PidsLimit = 7
	_, err := driver.createContainerConfig(task, cfg, "org/repo:0.1")
	require.Error(t, err)
	require.Contains(t, err.Error(), `pids_limit cannot be greater than the pids_limit of the plugin config`)

	// Task PidsLimit should override plugin PidsLimit.
	cfg.PidsLimit = 3
	opts, err := driver.createContainerConfig(task, cfg, "org/repo:0.1")
	require.NoError(t, err)
	require.Equal(t, pointer.Of(int64(3)), opts.HostConfig.PidsLimit)
}

func TestDockerDriver_PidsLimit(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)

	task, cfg, _ := dockerTask(t)

	cfg.PidsLimit = 1
	cfg.Command = "/bin/sh"
	cfg.Args = []string{"-c", "sleep 5 & sleep 5 & sleep 5"}
	require.NoError(t, task.EncodeConcreteDriverConfig(cfg))

	_, _, _, cleanup := dockerSetup(t, task, nil)
	defer cleanup()

	// Check that data was written to the directory.
	outputFile := filepath.Join(task.TaskDir().LogDir, "redis-demo.stderr.0")
	exp := "can't fork"
	tu.WaitForResult(func() (bool, error) {
		act, err := os.ReadFile(outputFile)
		if err != nil {
			return false, err
		}
		if !strings.Contains(string(act), exp) {
			return false, fmt.Errorf("Expected %q in output %q", exp, string(act))
		}
		return true, nil
	}, func(err error) {
		require.NoError(t, err)
	})
}
