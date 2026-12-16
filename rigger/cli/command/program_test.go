// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca/norca/api"

	rigger "github.com/bacanoo-io/norca/rigger"
)

// refusingAPI is a cluster that no command may talk to: each request fails
// the test.
func refusingAPI(t *testing.T) {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a request reached the cluster: %s %s", r.Method, r.URL.RequestURI())
		http.Error(w, "no request is expected", http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("NORCA_ADDR", srv.URL)
	t.Setenv("NORCA_NAMESPACE", "")
}

// A command of a cluster typed to rigger out of habit asks the cluster
// nothing: it writes the norca rigger command of the arguments as they were
// given, and exits with 1.
//
//nolint:paralleltest // the cluster is of the environment (t.Setenv)
func TestRiggerProgram_ClusterCommandHint(t *testing.T) {
	refusingAPI(t)

	tests := []struct {
		args []string
		// command is the command the hint names, without its arguments.
		command string
		// line is the command line of the hint, when it is not args as
		// they are; windowsLine is the line in PowerShell, when it is not
		// line.
		line        string
		windowsLine string
	}{
		{args: []string{cmdStack, cmdApply, shopDir, "-f", "a.vars.hcl"}, command: "rigger stack apply"},
		{args: []string{cmdStack, cmdPlan, shopDir, optAdoptLong}, command: "rigger stack plan"},
		// A flag rigger hides (showOnly) is one norca rigger takes.
		{args: []string{cmdStack, cmdPlan, shopDir, "--upgrade"}, command: "rigger stack plan"},
		{args: []string{cmdStack, cmdStatus}, command: "rigger stack status"},
		{args: []string{cmdStack, cmdDestroy, "acme/data-platform", "--namespace", "data"}, command: "rigger stack destroy"},
		{args: []string{cmdInstall, "./modules/web", flagName, riggerRelease, flagVar, "count=2"}, command: "rigger install"},
		{args: []string{cmdRelease, cmdList}, command: "rigger release list"},
		{args: []string{cmdRelease, cmdStatus, riggerRelease}, command: "rigger release status"},
		{args: []string{cmdRelease, "history", riggerRelease}, command: "rigger release history"},
		{args: []string{cmdRelease, "rollback", riggerRelease, "3"}, command: "rigger release rollback"},
		{args: []string{cmdRelease, cmdTest, riggerRelease}, command: "rigger release test"},
		{args: []string{cmdRelease, cmdUninstall, riggerRelease}, command: "rigger release uninstall"},
		{args: []string{cmdOperation, "follow", operationName}, command: "rigger operation follow"},
		{args: []string{cmdOperation, "cancel", operationName}, command: "rigger operation cancel"},
		{args: []string{cmdOperation, cmdStatus, operationName}, command: "rigger operation status"},
		{args: []string{cmdRegistry, cmdList}, command: "rigger registry list"},
		{args: []string{cmdRegistry, cmdStatus, fakeGlobal}, command: "rigger registry status"},
		{args: []string{cmdRegistry, cmdRegistrySync, fakeGlobal}, command: "rigger registry sync"},
		{args: []string{cmdRegistry, cmdRegistrySelect, fakeGlobal, fakeModule, registryRedis}, command: "rigger registry select"},
		{args: []string{cmdRegistry, cmdRegistryUnselect, fakeGlobal, fakeModule, registryRedis}, command: "rigger registry unselect"},
		{args: []string{cmdRegistry, cmdRegistrySearch, fakeGlobal, searchText}, command: "rigger registry search"},
		{args: []string{cmdBundle, cmdImport, "platform.riggerbundle"}, command: "rigger bundle import"},
		{
			// A flag of the program before the command, and words a shell
			// would split or expand, come back as a shell reads them.
			args:        []string{flagLogLevel, levelOfTheTests, cmdStack, cmdApply, "my shop", flagVar, "motto=it's on"},
			command:     "rigger stack apply",
			line:        `-log-level error stack apply 'my shop' -var 'motto=it'\''s on'`,
			windowsLine: `-log-level error stack apply 'my shop' -var 'motto=it''s on'`,
		},
		{
			// The address of a source without its credentials.
			args:        []string{cmdInstall, "https://bob:s3cret@git.example.com/acme/web.git", flagName, riggerRelease},
			command:     "rigger install",
			line:        "install https://xxxxx@git.example.com/acme/web.git -name " + riggerRelease,
			windowsLine: "install 'https://xxxxx@git.example.com/acme/web.git' -name " + riggerRelease,
		},
	}

	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer

			code := Run(t.Context(), tt.args, &stdout, &stderr)

			line := cmp.Or(tt.line, strings.Join(tt.args, " "))
			if runtime.GOOS == windowsOS {
				line = cmp.Or(tt.windowsLine, line)
			}

			want := tt.command + " talks to a cluster; run: norca rigger " + line + "\n"

			if code != exitError || stderr.String() != want || stdout.Len() != 0 {
				t.Errorf("exit %d, stdout %q, stderr %q; want %d and %q", code, stdout.String(), stderr.String(), exitError, want)
			}
		})
	}
}

// The help of a command of a cluster in rigger says where it runs, and the
// commands of norca rigger are the commands themselves; the help of rigger
// lists them apart.
func TestRiggerProgram_ClusterCommandHelp(t *testing.T) {
	t.Parallel()

	code, stdout, _ := runProgram(t, riggerProgram, cmdStack, cmdApply, optHelp)
	if code != exitOK || !strings.Contains(stdout, "rigger stack apply talks to a cluster: run it as norca rigger stack apply.") {
		t.Errorf("rigger stack apply --help = %d:\n%s", code, stdout)
	}

	code, stdout, _ = runProgram(t, riggerProgram, cmdHelp)
	if code != exitOK || !strings.Contains(stdout, "Talk to a cluster (run them as norca rigger):") || !strings.Contains(stdout, "changes no cluster") {
		t.Errorf("rigger help = %d:\n%s", code, stdout)
	}

	code, stdout, _ = runProgram(t, clusterProgram, cmdStack, cmdApply, optHelp)
	if code != exitOK || strings.Contains(stdout, "talks to a cluster") || !strings.Contains(stdout, "Send a stack to the servers") {
		t.Errorf("norca rigger stack apply --help = %d:\n%s", code, stdout)
	}
}

// Each command of a cluster, and only those, runs as norca rigger only:
// rigger keeps every command that writes, checks, renders, signs and
// publishes, and norca rigger has them all. operator init and generate
// examples are commands of the rigger program only (their packages test
// them through it).
func TestRiggerProgram_AuthoringCommands(t *testing.T) {
	t.Parallel()

	authoring := [][]string{
		{cmdStack, cmdValidate},
		{cmdStack, cmdSync},
		{cmdStack, cmdVendor},
		{cmdStack, cmdRender},
		{cmdStack, cmdPublish},
		{cmdModule, cmdValidate},
		{cmdModule, cmdTest},
		{cmdModule, cmdRender},
		{cmdModule, cmdPublish},
		{cmdFmt},
		{cmdSearch},
		{cmdShow},
		{cmdKey, "generate"},
		{cmdKey, "sign"},
		{cmdKey, "verify"},
		{cmdIndex, cmdUpdate},
		{cmdIndex, cmdCheck},
		{cmdLogin},
		{cmdLogout},
		{cmdBundle, cmdCreate},
		{cmdBundle, "inspect"},
		{cmdCache, "clean"},
		{cmdCache, cmdImport},
		{cmdVersion},
	}

	rig := newTestRoot()

	a := &app{prog: clusterProgram, stdout: io.Discard, stderr: io.Discard}
	cluster := a.newRoot()

	for _, path := range authoring {
		for _, root := range []*cobra.Command{rig, cluster} {
			c, rest, err := root.Find(path)
			if err != nil || len(rest) > 0 || c.Name() != path[len(path)-1] {
				t.Errorf("%s %s: not a command (%v)", root.Name(), strings.Join(path, " "), err)

				continue
			}

			if _, ok := c.Annotations[clusterAnnotation]; ok {
				t.Errorf("%s %s runs as norca rigger only", root.Name(), strings.Join(path, " "))
			}
		}
	}

	var hinted []string

	walkCommands(rig, func(c *cobra.Command) {
		if run, ok := c.Annotations[clusterAnnotation]; ok {
			hinted = append(hinted, run)
		}
	})

	walkCommands(cluster, func(c *cobra.Command) {
		if _, ok := c.Annotations[clusterAnnotation]; ok {
			t.Errorf("norca rigger %s is a hint", c.CommandPath())
		}
	})

	want := []string{
		"norca rigger bundle import", "norca rigger install",
		"norca rigger operation cancel", "norca rigger operation follow", "norca rigger operation status",
		"norca rigger registry list", "norca rigger registry search", "norca rigger registry select",
		"norca rigger registry status", "norca rigger registry sync", "norca rigger registry unselect",
		"norca rigger release history", "norca rigger release list", "norca rigger release rollback",
		"norca rigger release status", "norca rigger release test", "norca rigger release uninstall",
		"norca rigger stack apply", "norca rigger stack destroy", "norca rigger stack plan", "norca rigger stack status",
	}

	if slices.Sort(hinted); !slices.Equal(hinted, want) {
		t.Errorf("the commands of a cluster in rigger:\n%q\nwant\n%q", hinted, want)
	}
}

// walkCommands calls fn with each command under c.
func walkCommands(c *cobra.Command, fn func(*cobra.Command)) {
	for _, sub := range c.Commands() {
		fn(sub)
		walkCommands(sub, fn)
	}
}

// The commands that write and check work in rigger without a cluster: a
// module validates, renders and is formatted, a stack of it validates and
// renders, a key is generated and the cache cleaned; the cluster is asked
// nothing.
func TestRiggerProgram_AuthoringCommandsRun(t *testing.T) {
	refusingAPI(t)
	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())
	t.Setenv(passwordEnv, "")

	stack := writeTree(t, regionalFiles("eu"))
	module := filepath.Join(stack, "modules", "web")
	keys := t.TempDir()

	riggerRun(t, exitOK, nil, cmdModule, cmdValidate, module)
	riggerRun(t, exitOK, []string{"apps/web"}, cmdModule, cmdRender, module, flagVar, "replicas=2")
	riggerRun(t, exitOK, nil, cmdFmt, "--check", module)
	riggerRun(t, exitOK, nil, cmdStack, cmdValidate, stack)
	riggerRun(t, exitOK, nil, cmdStack, cmdRender, stack)
	riggerRun(t, exitOK, nil, cmdKey, "generate", "--out", filepath.Join(keys, "k"))
	riggerRun(t, exitOK, nil, cmdCache, "clean")
}

// packageAPI is a cluster that refuses a stack apply after it read it: it
// records each request of the apply and the Accept header the client sent
// it. With diagnostics it refuses with them, as the servers do for a client
// that asks for JSON.
type packageAPI struct {
	diagnostics []api.RiggerDiagnostic

	mu       sync.Mutex
	requests []api.RiggerStackRequest
	accept   []string
	paths    []string
}

func (p *packageAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.paths = append(p.paths, r.Method+" "+r.URL.Path)

	if r.URL.Path != "/v1/rigger/stack/apply" {
		http.NotFound(w, r)

		return
	}

	var req api.RiggerStackRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	p.requests = append(p.requests, req)
	p.accept = append(p.accept, r.Header.Get("Accept"))

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)

	_ = json.NewEncoder(w).Encode(map[string]any{"Error": "the stack does not evaluate", "Diagnostics": p.diagnostics})
}

// startPackageAPI serves a packageAPI and points the environment of the
// commands at it.
func startPackageAPI(t *testing.T, diags ...api.RiggerDiagnostic) *packageAPI {
	t.Helper()

	fake := &packageAPI{diagnostics: diags}

	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	t.Setenv("NORCA_ADDR", srv.URL)
	t.Setenv("NORCA_REGION", "")
	t.Setenv("NORCA_NAMESPACE", "")
	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())

	return fake
}

// packageEntries are the names of the files of a package archive.
func packageEntries(t *testing.T, archive []byte) []string {
	t.Helper()

	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatalf("the files are no gzip archive: %v", err)
	}

	tr := tar.NewReader(gz)

	var names []string

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names
		}

		if err != nil {
			t.Fatal(err)
		}

		names = append(names, h.Name)
	}
}

// norca rigger stack apply of a directory sends the stack as a package:
// its files with the manifest of every source it uses, never a source the
// servers would fetch.
func TestNorcaRigger_SendsPackage(t *testing.T) {
	fake := startPackageAPI(t)

	root := t.TempDir()
	for name, data := range regionalFiles("") {
		writeFile(t, filepath.Join(root, "shop", name), data)
	}

	t.Chdir(root)

	var stdout, stderr bytes.Buffer
	if code := RunProgram(t.Context(), clusterProgram, []string{cmdStack, cmdApply, shopDir}, &stdout, &stderr); code != exitError {
		t.Fatalf("exit %d, want %d (the fake refuses the apply)\nstderr:\n%s", code, exitError, stderr.String())
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.requests) != 1 {
		t.Fatalf("requests %q, want one apply", fake.paths)
	}

	req := fake.requests[0]
	if req.Source != "" || len(req.Files) == 0 {
		t.Fatalf("the request has the source %q and %d bytes of files; want files only", req.Source, len(req.Files))
	}

	entries := packageEntries(t, req.Files)
	if !slices.Contains(entries, rigger.PackageManifestFile) || !slices.Contains(entries, stackFile) {
		t.Errorf("the package holds %q; want %s and %s", entries, rigger.PackageManifestFile, stackFile)
	}
}

// --server is no flag of norca rigger, which always sends to the servers;
// RIGGER_SERVER is read by nothing: neither an error of its value nor a
// stack command of rigger that talks to a cluster.
func TestNorcaRigger_NoServerFlag(t *testing.T) {
	refusingAPI(t)

	for _, args := range [][]string{
		{cmdStack, cmdApply, shopDir, optServerFlag},
		{cmdInstall, "./web", flagName, riggerRelease, optServerFlag},
		{cmdBundle, cmdImport, "platform.riggerbundle", optServerFlag},
	} {
		code, _, stderr := runProgram(t, clusterProgram, args...)
		if code != exitError || !strings.Contains(stderr, "unknown flag: --server") {
			t.Errorf("norca rigger %s = %d, stderr %q; want the unknown flag", strings.Join(args, " "), code, stderr)
		}
	}

	t.Setenv("RIGGER_SERVER", "yes")

	if code, _, stderr := runProgram(t, riggerProgram, cmdVersion); code != exitOK {
		t.Errorf("rigger version with RIGGER_SERVER=yes = %d, stderr %q", code, stderr)
	}

	t.Setenv("RIGGER_SERVER", "1")

	code, _, stderr := runProgram(t, riggerProgram, cmdStack, cmdPlan, shopDir)
	if code != exitError || !strings.HasPrefix(stderr, "rigger stack plan talks to a cluster; run: norca rigger stack plan ./shop") {
		t.Errorf("rigger stack plan with RIGGER_SERVER=1 = %d, stderr %q", code, stderr)
	}
}

// The words of the tests of the two programs.
const (
	// optServerFlag is the flag of the server mode the programs no longer
	// have.
	optServerFlag = "--server"
	shopDir       = "./shop"
	cmdUninstall  = "uninstall"
	cmdCache      = "cache"
	operationName = "op1"
)

// A refusal of the servers with diagnostics, which norca rigger asks for
// (Accept: application/json), is written as a diagnostic of the engine
// here: the file of the package, its line and column, the summary and the
// detail.
//
//nolint:paralleltest // the cluster is of the environment (t.Setenv)
func TestNorcaRigger_Diagnostics(t *testing.T) {
	fake := startPackageAPI(t, api.RiggerDiagnostic{
		Severity: "error", Summary: "Unsupported argument",
		Detail:   `An argument named "replica" is not expected here.`,
		Filename: "modules/web/main.norca.hcl", Line: 3, Column: 5,
	})

	dir := writeTree(t, regionalFiles(""))

	code, stdout, stderr := runProgram(t, clusterProgram, cmdStack, cmdApply, dir)

	want := "Error: modules/web/main.norca.hcl:3,5: Unsupported argument\n\nAn argument named \"replica\" is not expected here.\n"
	if code != exitError || !strings.Contains(stderr, want) || !strings.Contains(stderr, "In "+dir+":") {
		t.Errorf("exit %d, stdout %q, stderr:\n%s\nwant %d and:\n%s", code, stdout, stderr, exitError, want)
	}

	if strings.Contains(stderr, "Unexpected response code") {
		t.Errorf("the error of the response is written beside its diagnostics:\n%s", stderr)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()

	if !slices.Equal(fake.accept, []string{"application/json"}) {
		t.Errorf("Accept %q, want application/json", fake.accept)
	}
}

// The diagnostics of an install of a module by its address are written
// under the address without its credentials and query.
func TestWriteServerDiags_Address(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	diags := []api.RiggerDiagnostic{{Summary: "Module not found"}}
	if err := writeServerDiags(&out, "oci://registry.example.com/acme/web?token=s3cret", diags); err != nil {
		t.Fatal(err)
	}

	if want := "In oci://registry.example.com/acme/web?xxxxx:\nError: Module not found\n"; !strings.HasPrefix(out.String(), want) {
		t.Errorf("output %q, want it to start with %q", out.String(), want)
	}
}

// A diagnostic names as much of its place as it has.
func TestDiagPlace(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		diag     api.RiggerDiagnostic
		expected string
	}{
		{name: "of the servers", diag: api.RiggerDiagnostic{}, expected: ""},
		{name: "a file", diag: api.RiggerDiagnostic{Filename: stackFile}, expected: stackFile + ": "},
		{name: "a line", diag: api.RiggerDiagnostic{Filename: stackFile, Line: 4}, expected: stackFile + ":4: "},
		{name: "a column", diag: api.RiggerDiagnostic{Filename: stackFile, Line: 4, Column: 2}, expected: stackFile + ":4,2: "},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := diagPlace(tt.diag); got != tt.expected {
				t.Errorf("diagPlace() = %q, want %q", got, tt.expected)
			}
		})
	}
}

// A word a shell reads as it is stays as it is; any other is quoted so that
// a shell reads it back as one word.
func TestShellWords(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		args  []string
		posix string
		// powerShell is the line in PowerShell, when it is not posix.
		powerShell string
	}{
		{name: "plain", args: []string{cmdStack, cmdApply, shopDir, "-f", "values/dev.vars.hcl", "--adopt"}, posix: "stack apply ./shop -f values/dev.vars.hcl --adopt"},
		{name: "a space", args: []string{"my shop"}, posix: "'my shop'"},
		{name: "a quote", args: []string{"it's"}, posix: `'it'\''s'`, powerShell: "'it''s'"},
		{name: "a constraint", args: []string{"~> 1.2"}, posix: "'~> 1.2'"},
		{name: "a dollar", args: []string{"$HOME"}, posix: "'$HOME'"},
		{name: "a backtick", args: []string{"a`b"}, posix: "'a`b'"},
		{name: "a list", args: []string{"a,b"}, posix: "a,b", powerShell: "'a,b'"},
		{name: "a splat", args: []string{"@vars"}, posix: "@vars", powerShell: "'@vars'"},
		{name: "a windows path", args: []string{`C:\shop`}, posix: `'C:\shop'`, powerShell: `C:\shop`},
		{name: "empty", args: []string{""}, posix: "''"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := shellWords(tt.args, posixQuoting); got != tt.posix {
				t.Errorf("shellWords(%q, posix) = %q, want %q", tt.args, got, tt.posix)
			}

			want := cmp.Or(tt.powerShell, tt.posix)
			if got := shellWords(tt.args, powerShellQuoting); got != want {
				t.Errorf("shellWords(%q, PowerShell) = %q, want %q", tt.args, got, want)
			}
		})
	}
}

// The hint repeats the address of a source without its credentials and
// query, also as the value of a flag; the value of a -var as typed.
func TestHintWords(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		args     []string
		expected []string
	}{
		{
			name:     "an address",
			args:     []string{cmdInstall, "https://bob:s3cret@git.example.com/acme/web.git", flagName, riggerRelease},
			expected: []string{cmdInstall, "https://xxxxx@git.example.com/acme/web.git", flagName, riggerRelease},
		},
		{
			name:     "a query",
			args:     []string{cmdStack, cmdApply, "oci://registry.example.com/acme/shop?token=s3cret"},
			expected: []string{cmdStack, cmdApply, "oci://registry.example.com/acme/shop?xxxxx"},
		},
		{
			name:     "the value of a flag",
			args:     []string{cmdInstall, "--source=https://bob:s3cret@git.example.com/acme/web.git"},
			expected: []string{cmdInstall, "--source=https://xxxxx@git.example.com/acme/web.git"},
		},
		{
			name:     "a var",
			args:     []string{cmdInstall, shopDir, flagVar, "url=https://bob:s3cret@git.example.com/x", "--var=token=https://a:b@h/x?y"},
			expected: []string{cmdInstall, shopDir, flagVar, "url=https://bob:s3cret@git.example.com/x", "--var=token=https://a:b@h/x?y"},
		},
		{
			name:     "plain words",
			args:     []string{cmdStack, cmdApply, shopDir, "-f", "values/dev.vars.hcl", "acme/data-platform"},
			expected: []string{cmdStack, cmdApply, shopDir, "-f", "values/dev.vars.hcl", "acme/data-platform"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := hintWords(tt.args); !slices.Equal(got, tt.expected) {
				t.Errorf("hintWords(%q) = %q, want %q", tt.args, got, tt.expected)
			}
		})
	}
}
