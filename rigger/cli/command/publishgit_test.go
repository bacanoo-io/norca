// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const (
	// listedGreeter is what rigger index update says of a version whose
	// signature a key of the namespace made.
	listedGreeter = "listed module acme/greeter 1.0.0"
	// taggedGreeter is what a publish of the greeter 1.0.0 says of its tag.
	taggedGreeter = "as greeter/v1.0.0"
	// notCommitted is the refusal of a publish with changes on disk.
	notCommitted = "changes that are not committed"
	// listedGreeting is what rigger index update says of the stack
	// greeting 1.0.0.
	listedGreeting = "listed stack acme/greeting 1.0.0"
	// taggedGreeter12 is what a publish of the greeter 1.2.0 says of its
	// tag.
	taggedGreeter12 = "as greeter/v1.2.0"
	// childOutputs is a file of the child module of childRepo.
	childOutputs = "lib/x/outputs.hcl"
)

// publishEnv gives a publish its cache, the password of its key and the
// author of its commits, and returns the directory of a new key pair acme.
func publishEnv(t *testing.T) string {
	t.Helper()

	t.Setenv("RIGGER_CACHE_DIR", t.TempDir())
	t.Setenv(passwordEnv, "secret")

	for _, v := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(v, "t")
	}

	for _, v := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(v, "t@example.org")
	}

	keys := t.TempDir()
	riggerRun(t, exitOK, []string{wroteLock}, "key", "generate", "-out", filepath.Join(keys, "acme"))

	return keys
}

// acmeRegistry is a registry of the shape of the global one: its namespace
// acme lists the repository, served over http on this machine (an index
// names repositories read over https, http only on this machine), and has
// the public key of keys.
func acmeRegistry(t *testing.T, repo, keys string) string {
	t.Helper()

	pub, err := os.ReadFile(filepath.Join(keys, "acme.pub"))
	if err != nil {
		t.Fatal(err)
	}

	return writeTree(t, map[string]string{
		"namespaces/acme.json": `{"name": "acme", "owner": "acme", "repositories": [{"url": "` + servedRepo(t, repo) + `", "layout": "registry"}]}` + "\n",
		"keys/acme/acme.pub":   string(pub),
	})
}

// checkedOutWithCRLF turns core.autocrlf on in the repository and checks
// the files of dir out again: they have CRLF on disk and LF in the
// repository, and git status is clean.
func checkedOutWithCRLF(t *testing.T, repo, dir string) {
	t.Helper()

	gitIn(t, repo, "config", "core.autocrlf", "true")

	entries, err := os.ReadDir(filepath.Join(repo, dir))
	if err != nil {
		t.Fatal(err)
	}

	for _, e := range entries {
		if e.IsDir() {
			continue
		}

		if err := os.Remove(filepath.Join(repo, dir, e.Name())); err != nil {
			t.Fatal(err)
		}
	}

	gitIn(t, repo, "checkout", "--", dir)

	data, err := os.ReadFile(filepath.Join(repo, dir, metadataFile))
	if err != nil || !strings.Contains(string(data), "\r\n") {
		t.Fatalf("%s/%s has no CRLF after the checkout (%v):\n%q", dir, metadataFile, err, data)
	}
}

// childRepo is greeterRepo whose greeter calls the module lib/x, outside
// its own directory.
func childRepo(t *testing.T) string {
	t.Helper()

	repo := greeterRepo(t, bundledVersion)

	writeFile(t, filepath.Join(repo, "modules", "greeter", "modules.hcl"), "module \"x\" {\n  source = \"../../lib/x\"\n}\n")
	writeFile(t, filepath.Join(repo, "lib", "x", metadataFile), "module {\n  name    = \"x\"\n  version = \"1.0.0\"\n  library = true\n}\n")
	writeFile(t, filepath.Join(repo, childOutputs), "output \"name\" {\n  value = \"x\"\n}\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "--quiet", "-m", "greeter calls lib/x")

	return repo
}

// The signature of a published version is of the tree its tag names: the
// registry, which reads that tree, lists the version.
func TestPublishGit_SignsCommittedTree(t *testing.T) {
	tests := []struct {
		name    string
		repo    func(t *testing.T) string
		prepare func(t *testing.T, repo string)
	}{
		{
			name:    "the work tree as it was committed",
			prepare: func(*testing.T, string) {},
		},
		{
			name: "core.autocrlf: CRLF in the work tree, LF in the repository",
			prepare: func(t *testing.T, repo string) {
				t.Helper()
				checkedOutWithCRLF(t, repo, "modules/greeter")
			},
		},
		{
			name: "a file that git ignores under the module",
			prepare: func(t *testing.T, repo string) {
				t.Helper()

				writeFile(t, filepath.Join(repo, ".gitignore"), "*.bak\n")
				gitIn(t, repo, "add", "-A")
				gitIn(t, repo, "commit", "--quiet", "-m", "ignore")
				writeFile(t, filepath.Join(repo, "modules", "greeter", "files", "notes.bak"), "left by an editor\n")
			},
		},
		{
			name:    "a child module outside the directory of the module",
			repo:    childRepo,
			prepare: func(*testing.T, string) {},
		},
		{
			name: "a linked work tree of the repository",
			prepare: func(t *testing.T, repo string) {
				t.Helper()

				// The module is published from the linked work tree; the
				// registry reads the repository.
				linked := filepath.Join(t.TempDir(), "linked")
				gitIn(t, repo, "worktree", "add", "--quiet", "--detach", linked)
				t.Chdir(filepath.Join(linked, "modules", "greeter"))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.repo == nil {
				tt.repo = func(t *testing.T) string {
					t.Helper()

					return greeterRepo(t, bundledVersion)
				}
			}

			repo := tt.repo(t)
			keys := publishEnv(t)

			t.Chdir(filepath.Join(repo, "modules", "greeter"))
			tt.prepare(t, repo)

			riggerRun(t, exitOK, []string{"signed greeter 1.0.0", taggedGreeter}, "module", "publish", "-key", filepath.Join(keys, "acme.key"))

			reg := acmeRegistry(t, repo, keys)
			riggerRun(t, exitOK, []string{listedGreeter}, "index", "update", "-dir", reg, "-today", "2026-11-18")
		})
	}
}

// A change of a child module that is not committed is not in the tree of
// the tag: the publish refuses it as it refuses one of the module itself,
// and makes no tag.
//
//nolint:paralleltest // publishEnv sets the environment of the publish (t.Setenv)
func TestPublishGit_ChildNotCommitted(t *testing.T) {
	repo := childRepo(t)
	keys := publishEnv(t)
	module := filepath.Join(repo, "modules", "greeter")
	key := filepath.Join(keys, "acme.key")

	writeFile(t, filepath.Join(repo, childOutputs), "output \"name\" {\n  value = \"changed\"\n}\n")

	code, stdout, stderr := riggerRunAll(t, "module", "publish", module, "-key", key)
	if code != exitError || !strings.Contains(stderr, notCommitted) || !strings.Contains(stderr, childOutputs) {
		t.Fatalf("publish with a changed child = %d, want the refusal of %s\nstdout:\n%s\nstderr:\n%s", code, childOutputs, stdout, stderr)
	}

	// Committed, the change is published, and the registry lists the version.
	gitIn(t, repo, "commit", "--quiet", "-am", "x says changed")
	riggerRun(t, exitOK, []string{taggedGreeter}, "module", "publish", module, "-key", key)

	reg := acmeRegistry(t, repo, keys)
	riggerRun(t, exitOK, []string{listedGreeter}, "index", "update", "-dir", reg, "-today", "2026-11-18")
}

// A module that is valid only with a file that git ignores is valid on
// disk and not in its commit, which is what a registry reads: it is not
// tagged, so its version is not lost.
//
//nolint:paralleltest // publishEnv sets the environment of the publish (t.Setenv)
func TestPublishGit_CommitLacksFile(t *testing.T) {
	repo := greeterRepo(t, bundledVersion)
	keys := publishEnv(t)
	module := filepath.Join(repo, "modules", "greeter")
	key := filepath.Join(keys, "acme.key")

	writeFile(t, filepath.Join(repo, ".gitignore"), "motd.txt\n")
	writeFile(t, filepath.Join(module, "files", "motd.txt"), "welcome\n")
	writeFile(t, filepath.Join(module, "g.var.hcl"),
		"variable \"g\" {\n  path = \"greeter/${rigger.release}\"\n\n  items {\n    text = var.text\n    motd = file(\"files/motd.txt\")\n  }\n}\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "--quiet", "-m", "greeter reads files/motd.txt")

	riggerRun(t, exitOK, []string{isValid}, "module", "validate", module)

	code, stdout, stderr := riggerRunAll(t, "module", "publish", module, "-key", key)
	if code != exitError || !strings.Contains(stderr, "as the commit") || !strings.Contains(stderr, "motd.txt") || !strings.Contains(stderr, "nothing is tagged") {
		t.Fatalf("publish of a commit without a file of the module = %d, want the diagnostics of the commit\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}

	// With the file committed the same version is published: no tag was made.
	gitIn(t, repo, "add", "--force", "modules/greeter/files/motd.txt")
	gitIn(t, repo, "commit", "--quiet", "-m", "the file of the greeter")
	riggerRun(t, exitOK, []string{taggedGreeter}, "module", "publish", module, "-key", key)

	reg := acmeRegistry(t, repo, keys)
	riggerRun(t, exitOK, []string{listedGreeter}, "index", "update", "-dir", reg, "-today", "2026-11-18")
}

// The commit of the signature must have the files that were signed: when a
// hook changes the module in it, the signature is of another tree, and no
// tag is made.
//
//nolint:paralleltest // publishEnv sets the environment of the publish (t.Setenv)
func TestPublishGit_HookChangesSignedTree(t *testing.T) {
	repo := greeterRepo(t, bundledVersion)
	keys := publishEnv(t)
	module := filepath.Join(repo, "modules", "greeter")

	preCommitHook(t, repo, "echo '# added by a hook' >> modules/greeter/variables.hcl\ngit add modules/greeter/variables.hcl\n")

	code, stdout, stderr := riggerRunAll(t, "module", "publish", module, "-key", filepath.Join(keys, "acme.key"))
	if code != exitError || !strings.Contains(stderr, "changed more of the version than its signatures") {
		t.Fatalf("publish with a hook that changes the module = %d, want a refusal\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}

	if strings.Contains(stdout, "tagged") {
		t.Fatalf("the version was tagged:\n%s", stdout)
	}
}

// preCommitHook makes script the pre-commit hook of the repository, and
// returns its file.
func preCommitHook(t *testing.T, repo, script string) string {
	t.Helper()

	hook := filepath.Join(repo, ".git", "hooks", "pre-commit")
	writeFile(t, hook, "#!/bin/sh\n"+script)

	if err := os.Chmod(hook, 0o700); err != nil { //nolint:gosec // G302: git runs a hook only when it is executable
		t.Fatal(err)
	}

	return hook
}

// A commit of the signature that fails (a hook, no author, no gpg) leaves
// nothing behind, staged or on disk: the next publish finds the module as
// it was committed, and works.
//
//nolint:paralleltest // publishEnv sets the environment of the publish (t.Setenv)
func TestPublishGit_FailedCommit(t *testing.T) {
	repo := greeterRepo(t, bundledVersion)
	keys := publishEnv(t)
	module := filepath.Join(repo, "modules", "greeter")
	key := filepath.Join(keys, "acme.key")

	clean := func(when string) {
		t.Helper()

		status, err := gitOut(t.Context(), repo, "status", "--porcelain", "--ignored")
		if err != nil || status != "" {
			t.Fatalf("%s the repository has changes (%v):\n%s", when, err, status)
		}
	}

	hook := preCommitHook(t, repo, "exit 1\n")

	code, stdout, stderr := riggerRunAll(t, "module", "publish", module, "-key", key)
	if code != exitError || !strings.Contains(stderr, "git commit") || strings.Contains(stdout, "signed") {
		t.Fatalf("publish with a failing hook = %d, want the error of git commit and no signature\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}

	clean("after a commit of a new signature that failed")

	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}

	riggerRun(t, exitOK, []string{taggedGreeter}, "module", "publish", module, "-key", key)

	// Published again without its tag, the version has a signature of the
	// key already: a failed commit puts that one back.
	gitIn(t, repo, "tag", "-d", "greeter/v1.0.0")
	preCommitHook(t, repo, "exit 1\n")
	riggerRunErr(t, "git commit", "module", "publish", module, "-key", key)
	clean("after a commit of a signature that replaces one and failed")
}

// The lock file and the files of a published stack are signed as the
// repository has them too.
func TestPublishStack_SignsCommittedTree(t *testing.T) {
	repo := greeterRepo(t, bundledVersion)
	keys := publishEnv(t)
	key := filepath.Join(keys, "acme.key")

	riggerRun(t, exitOK, []string{taggedGreeter}, "module", "publish", filepath.Join(repo, "modules", "greeter"), "-key", key)

	reg := acmeRegistry(t, repo, keys)
	riggerRun(t, exitOK, []string{listedGreeter}, "index", "update", "-dir", reg, "-today", "2026-11-18")
	t.Setenv("RIGGER_GLOBAL_REGISTRY", reg)

	dir := filepath.Join(repo, "stacks", "greeting")
	writeFile(t, filepath.Join(dir, metadataFile), "stack {\n  name    = \"greeting\"\n  version = \"1.0.0\"\n}\n")
	writeFile(t, filepath.Join(dir, stackFile), "rigger {\n  name = \"greeting\"\n}\n\nmodule \"hello\" {\n  source  = \"acme/greeter\"\n  version = \"~> 1.0\"\n}\n")
	riggerRun(t, exitOK, []string{wroteLock}, "stack", "sync", dir)
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "--quiet", "-m", "greeting 1.0.0")
	checkedOutWithCRLF(t, repo, "stacks/greeting")

	riggerRun(t, exitOK, []string{"tagged stack greeting 1.0.0 as greeting/v1.0.0"}, "stack", "publish", dir, "-key", key)
	riggerRun(t, exitOK, []string{listedGreeting}, "index", "update", "-dir", reg, "-today", "2026-11-18")
}

// greetingStack writes the published stack greeting into repo, whose
// variable who has no default, and its lock file; the value files are the
// test's.
func greetingStack(t *testing.T, repo string) string {
	t.Helper()

	dir := filepath.Join(repo, "stacks", "greeting")
	writeFile(t, filepath.Join(dir, metadataFile), "stack {\n  name    = \"greeting\"\n  version = \"1.0.0\"\n}\n")
	writeFile(t, filepath.Join(dir, "variables.hcl"), "variable \"who\" {\n  type = string\n}\n")
	writeFile(t, filepath.Join(dir, stackFile), "rigger {\n  name = \"greeting\"\n}\n\nmodule \"hello\" {\n  source  = \"acme/greeter\"\n"+
		"  version = \"~> 1.0\"\n\n  values = {\n    text = \"hello ${var.who}\"\n  }\n}\n")
	riggerRun(t, exitOK, []string{wroteLock}, "stack", "sync", dir)

	return dir
}

// publishedGreeter publishes the greeter 1.0.0 of repo into a registry of
// the shape of the global one, which the test then uses as such, and
// returns the registry and the key.
func publishedGreeter(t *testing.T, repo string) (reg, key string) {
	t.Helper()

	keys := publishEnv(t)
	key = filepath.Join(keys, "acme.key")

	riggerRun(t, exitOK, []string{taggedGreeter}, "module", "publish", filepath.Join(repo, "modules", "greeter"), "-key", key)

	reg = acmeRegistry(t, repo, keys)
	riggerRun(t, exitOK, []string{listedGreeter}, "index", "update", "-dir", reg, "-today", "2026-11-18")
	t.Setenv("RIGGER_GLOBAL_REGISTRY", reg)

	return reg, key
}

// A published stack keeps its value files in examples/ (design 7.5):
// validate, publish and the registry evaluate it with them, as the README
// of examples/registry publishes data-platform (review 2026-11-28 R2).
//
//nolint:paralleltest // publishEnv and publishedGreeter set the environment (t.Setenv)
func TestPublishStack_ExampleValues(t *testing.T) {
	repo := greeterRepo(t, bundledVersion)
	reg, key := publishedGreeter(t, repo)

	dir := greetingStack(t, repo)
	writeFile(t, filepath.Join(dir, "examples", "world.vars.hcl"), "who = \"world\"\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "--quiet", "-m", "greeting 1.0.0")

	riggerRun(t, exitOK, []string{isValid}, "stack", "validate", dir)
	riggerRun(t, exitOK, []string{"tagged stack greeting 1.0.0 as greeting/v1.0.0"},
		"stack", "publish", dir, "-values", filepath.Join(dir, "examples", "world.vars.hcl"), "-key", key)
	riggerRun(t, exitOK, []string{listedGreeting}, "index", "update", "-dir", reg, "-today", "2026-11-18")
}

// A published stack whose commit has no value file for a variable without
// a default is refused with that cause, not with a file that is not
// committed: the values of --values are not published.
//
//nolint:paralleltest // publishEnv and publishedGreeter set the environment (t.Setenv)
func TestPublishStack_NoValueFile(t *testing.T) {
	repo := greeterRepo(t, bundledVersion)
	_, key := publishedGreeter(t, repo)

	dir := greetingStack(t, repo)
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "--quiet", "-m", "greeting 1.0.0")

	values := filepath.Join(t.TempDir(), "mine.vars.hcl")
	writeFile(t, values, "who = \"me\"\n")

	code, stdout, stderr := riggerRunAll(t, "stack", "publish", dir, "-values", values, "-key", key)
	if code != exitError || !strings.Contains(stderr, `"who"`) || !strings.Contains(stderr, "examples/") ||
		strings.Contains(stderr, "not committed") {
		t.Fatalf("publish without a committed value file = %d, want a refusal that names the variable and examples/\nstdout:\n%s\nstderr:\n%s",
			code, stdout, stderr)
	}
}

const (
	// germanNotGit is what git says in German outside a repository
	// (LANGUAGE=de with its translations installed).
	germanNotGit = "Schwerwiegend: Kein Git-Repository (oder irgendeines der Elternverzeichnisse): .git"
	// gitProgram is the name of the git program.
	gitProgram = "git"
)

// fakeGit puts a git program first on the PATH that answers every command
// as git does outside a repository, in German: the text on stderr and the
// exit code 128.
func fakeGit(t *testing.T) {
	t.Helper()

	dir := t.TempDir()

	name, script := gitProgram, "#!/bin/sh\necho '"+germanNotGit+"' >&2\nexit 128\n"
	if runtime.GOOS == "windows" {
		name, script = gitProgram+".bat", "@echo "+germanNotGit+" 1>&2\r\n@exit /b 128\r\n"
	}

	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil { //nolint:gosec // G306: a program of the test
		t.Fatal(err)
	}

	t.Setenv("PATH", dir)
}

// A module in no repository is told so whatever language git speaks: the
// text of git is not read (review 2026-12-01 round 2 C1).
//
//nolint:paralleltest // fakeGit sets the PATH (t.Setenv)
func TestPublishGit_NotGitInAnyLanguage(t *testing.T) {
	module := writeTree(t, map[string]string{metadataFile: greeterModule})

	fakeGit(t)

	code, _, stderr := riggerRunAll(t, "module", "publish", module)
	if code != exitError || !strings.Contains(stderr, "it is in none") {
		t.Errorf("publish = %d, stderr %q; want the module in no repository", code, stderr)
	}
}

// A publish says why git did not tell the repository of the module: the
// git program is missing, or git failed (here: a configuration it can't
// read), not that the module is in no repository (review 2026-11-28 R74).
func TestPublishGit_GitFails(t *testing.T) {
	repo := greeterRepo(t, bundledVersion)
	module := filepath.Join(repo, "modules", "greeter")

	t.Run("git fails", func(t *testing.T) {
		t.Setenv("GIT_CONFIG_PARAMETERS", "bogus")

		code, _, stderr := riggerRunAll(t, "module", "publish", module)
		if code != exitError || strings.Contains(stderr, "it is in none") || !strings.Contains(stderr, "git rev-parse") {
			t.Errorf("publish = %d, stderr %q; want the error of git", code, stderr)
		}
	})

	t.Run("no git", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())

		code, _, stderr := riggerRunAll(t, "module", "publish", module)
		if code != exitError || strings.Contains(stderr, "it is in none") || !strings.Contains(stderr, "git program") {
			t.Errorf("publish = %d, stderr %q; want the missing git program", code, stderr)
		}
	})
}
