// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing/fstest"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	gossh "golang.org/x/crypto/ssh"

	"github.com/bacanoo-io/norca/rigger/source"
)

// The fetcher reads git repositories with go-git, in the process: a server
// that embeds Rigger needs no git program (design/rig-integration.md 4.2 of
// norca). A repository on a URL is kept as a bare mirror in the cache; a
// repository on the local file system is read where it is.

// Credentials are what the fetcher authenticates to a git repository with.
// The host gives them per repository (SetCredentials); nil is anonymous.
type Credentials struct {
	// Username and Password authenticate over http(s); a token is the
	// password (the username is then "git" unless given).
	Username string
	Password string

	// SSHUser is the user of an ssh URL ("git" unless given). SSHKey is a
	// private key in PEM, with SSHKeyPassphrase if it is encrypted; without
	// a key, SSHAgent authenticates with the keys of the ssh agent.
	SSHUser          string
	SSHKey           []byte
	SSHKeyPassphrase string
	SSHAgent         bool

	// KnownHosts are the known hosts of ssh, in the format of the
	// known_hosts file; empty uses the files of the user (SSH_KNOWN_HOSTS,
	// else ~/.ssh/known_hosts).
	KnownHosts []byte
}

// CredentialsFunc returns the credentials of a repository (its address as
// a module source names it), nil for none.
type CredentialsFunc func(ctx context.Context, repository string) (*Credentials, error)

// SetCredentials sets how the fetcher finds the credentials of a
// repository. Without it every repository is read anonymously.
func (f *Fetcher) SetCredentials(fn CredentialsFunc) {
	f.credentials = fn
}

// fileURLPath returns the path of the URL of a file, given without its
// scheme. On Windows the path of file:///C:/repos/x is /C:/repos/x, and the
// slash before the drive is of the URL, not of the path.
func fileURLPath(p string, windows bool) string {
	if windows && len(p) >= 3 && p[0] == '/' && p[2] == ':' && (len(p) == 3 || p[3] == '/') &&
		(p[1] >= 'a' && p[1] <= 'z' || p[1] >= 'A' && p[1] <= 'Z') {
		return p[1:]
	}

	return p
}

// localPath returns the directory of a repository on the local file
// system: a file:// URL or an absolute path.
func localPath(repo string) (string, bool) {
	if p, ok := strings.CutPrefix(repo, "file://"); ok {
		return filepath.FromSlash(fileURLPath(p, runtime.GOOS == "windows")), true
	}

	if strings.HasPrefix(repo, "/") || filepath.IsAbs(repo) {
		return repo, true
	}

	return "", false
}

// remoteURL returns the URL a repository that is not on the local file
// system is read by. An address with credentials is refused
// (source.ErrCredentials): go-git would make its own authentication of them,
// bound to no origin, and keep them in the URL of every request, also after
// a redirect to another host; the mirror and the errors would keep them too.
func remoteURL(repo string) (string, error) {
	url := repositoryURL(repo)
	if err := source.CheckRepository(url); err != nil {
		return "", err
	}

	return url, nil
}

// errNoSSHCredentials is the error of an ssh repository its host gives no
// credentials for: neither a key nor the agent. The core reads no
// credential of its own (design 12.4); go-git, given none, would read the
// ssh agent of the process.
var errNoSSHCredentials = errors.New("no ssh credentials: the host gives a key or the ssh agent for it")

// IgnoreSSHConfig makes the git of the process ignore ~/.ssh/config, which
// go-git reads for the host and the port of every ssh address, whatever
// the credentials. A host that is not the machine of a user (a server)
// calls it once, before it fetches; it holds for the process, as the
// variable of go-git it sets (plumbing/transport/ssh.DefaultSSHConfig).
// The rigger program does not: the configuration of its user applies. It
// sets the variable once, however often it is called.
func IgnoreSSHConfig() { ignoreSSHConfig() }

var ignoreSSHConfig = sync.OnceFunc(func() { gitssh.DefaultSSHConfig = nil })

// auth returns the authentication of a repository, nil for anonymous. An
// ssh repository always has one: without credentials it is refused
// (errNoSSHCredentials).
func (f *Fetcher) auth(ctx context.Context, repo, url string) (transport.AuthMethod, error) {
	ssh := SSHRepository(url)

	if f.credentials == nil {
		if ssh {
			return nil, fmt.Errorf("%s: %w", source.Redact(repo), errNoSSHCredentials)
		}

		return nil, nil
	}

	c, err := f.credentials(ctx, repo)
	if err != nil {
		return nil, err
	}

	if c == nil {
		if ssh {
			return nil, fmt.Errorf("%s: %w", source.Redact(repo), errNoSSHCredentials)
		}

		return nil, nil
	}

	if !ssh {
		if c.Password == "" {
			return nil, nil
		}

		auth, err := newOriginAuth(repo, url, &githttp.BasicAuth{Username: cmp.Or(c.Username, "git"), Password: c.Password})
		if err != nil {
			return nil, err // not a nil *originAuth in the interface
		}

		return auth, nil
	}

	ep, err := transport.NewEndpoint(url)
	if err != nil {
		return nil, fmt.Errorf("the address of %s: %w", repo, err)
	}

	return sshAuth(repo, ep.User, c)
}

// sshAuth returns the ssh authentication of credentials: a key, else the
// agent, with the known hosts given; errNoSSHCredentials without either.
// The user is that of the credentials, else of the address, else git.
func sshAuth(repo, addressUser string, c *Credentials) (transport.AuthMethod, error) {
	user := cmp.Or(c.SSHUser, addressUser, "git")

	var cb gossh.HostKeyCallback

	if len(c.KnownHosts) > 0 {
		var err error
		if cb, err = knownHostsCallback(c.KnownHosts); err != nil {
			return nil, fmt.Errorf("the known hosts of %s: %w", repo, err)
		}
	}

	switch {
	case len(c.SSHKey) > 0:
		keys, err := gitssh.NewPublicKeys(user, c.SSHKey, c.SSHKeyPassphrase)
		if err != nil {
			return nil, fmt.Errorf("the ssh key of %s: %w", repo, err)
		}

		if cb != nil {
			keys.HostKeyCallback = cb
		}

		return keys, nil
	case c.SSHAgent:
		agent, err := gitssh.NewSSHAgentAuth(user)
		if err != nil {
			return nil, fmt.Errorf("the ssh agent for %s: %w: %w", repo, errNoSSHAgent, err)
		}

		if cb != nil {
			agent.HostKeyCallback = cb
		}

		return agent, nil
	default:
		return nil, fmt.Errorf("%s: %w", source.Redact(repo), errNoSSHCredentials)
	}
}

// knownHostsCallback returns the host key check of known hosts given as
// bytes: the parser of known_hosts reads files only, so they pass through a
// file of their own that is removed at once (the callback keeps what it
// read).
func knownHostsCallback(data []byte) (gossh.HostKeyCallback, error) {
	tmp, err := os.CreateTemp("", "rigger-known-hosts-")
	if err != nil {
		return nil, err
	}

	defer os.Remove(tmp.Name()) //nolint:errcheck // a temporary file

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()

		return nil, err
	}

	if err := tmp.Close(); err != nil {
		return nil, err
	}

	return gitssh.NewKnownHostsCallback(tmp.Name())
}

// openRepo returns the repository of repo: read in place when it is on the
// local file system, else its mirror in the cache, made or fetched once per
// run.
func (f *Fetcher) openRepo(ctx context.Context, repo string) (*git.Repository, error) {
	if dir, ok := localPath(repo); ok {
		r, err := git.PlainOpen(dir)
		if err != nil {
			if _, statErr := os.Stat(dir); errors.Is(statErr, fs.ErrNotExist) {
				return nil, fmt.Errorf("git repository %s: %w: %w", dir, errNoDirectory, err)
			}

			return nil, fmt.Errorf("git repository %s: %w", dir, err)
		}

		return r, nil
	}

	url, err := remoteURL(repo)
	if err != nil {
		return nil, err
	}

	dir := f.mirrorDir(repo)

	unlock, err := f.repos.lock(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if f.isUpdated(dir) {
		return git.PlainOpen(dir)
	}

	auth, err := f.auth(ctx, repo, url)
	if err != nil {
		return nil, err
	}

	r, err := f.fetchMirror(ctx, url, dir, auth)
	if err != nil {
		return nil, err
	}

	f.setUpdated(dir)

	return r, nil
}

// fetchMirror is updateMirror once per run for a repository that can't be
// reached: the error of the dial that failed is the answer for the rest of
// the run, without a dial (a network that drops packets makes each wait
// long). It is still an error the cache serves for (unreachable). A sync
// (refresh) dials whatever was before.
func (f *Fetcher) fetchMirror(ctx context.Context, url, dir string, auth transport.AuthMethod) (*git.Repository, error) {
	f.mu.Lock()
	away := f.away[dir]
	f.mu.Unlock()

	if away != nil {
		return nil, fmt.Errorf("%w (not dialled again in this run)", away)
	}

	r, err := f.updateMirror(ctx, url, dir, auth)
	if err != nil && unreachable(ctx, err) {
		f.mu.Lock()
		if f.away == nil {
			f.away = map[string]error{}
		}

		f.away[dir] = err
		f.mu.Unlock()
	}

	return r, err
}

// isUpdated reports whether the mirror in dir was fetched in this run.
func (f *Fetcher) isUpdated(dir string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.updated[dir]
}

// setUpdated records that the mirror in dir was fetched in this run.
func (f *Fetcher) setUpdated(dir string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.updated[dir] = true
}

// updateMirror fetches the mirror in dir, or clones it when there is none.
// The lock of the fetcher is of one run: another run of the program may
// use the same cache, so a clone is made in a directory of its own and
// renamed into place when it is complete. A clone that fails removes only
// what it wrote, and of two clones at once the first is kept.
//
// What one clone or fetch writes is bounded by Limits.MirrorBytes; the
// repository returned is opened again without the bound, for reading.
func (f *Fetcher) updateMirror(ctx context.Context, url, dir string, auth transport.AuthMethod) (*git.Repository, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	budget := &mirrorBudget{limit: f.limits.MirrorBytes, setting: f.limits.Settings.MirrorBytes, cancel: cancel}

	// go-git dials ssh without the context: its proxy brings it (sshProxy).
	proxyOpts, endProxy := sshProxy(ctx, url)
	defer endProxy()

	if _, err := git.PlainOpen(dir); err == nil {
		return fetchMirror(ctx, url, dir, auth, proxyOpts, budget)
	}

	if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
		return nil, err
	}

	removeStale(filepath.Dir(dir), time.Now())

	tmp, err := os.MkdirTemp(filepath.Dir(dir), filepath.Base(dir)+".tmp-")
	if err != nil {
		return nil, err
	}

	if err := cloneMirror(ctx, tmp, budget, &git.CloneOptions{URL: url, Auth: auth, Mirror: true, Tags: git.AllTags, ProxyOptions: proxyOpts}); err != nil {
		budget.closeFiles()

		_ = os.RemoveAll(tmp)

		if budget.wasExceeded() {
			err = budget.err()
		}

		return nil, fmt.Errorf("git clone %s: %w", source.Redact(url), err)
	}

	if err := os.Rename(tmp, dir); err != nil {
		_ = os.RemoveAll(tmp)

		// Another run cloned it meanwhile: its mirror is the mirror.
		if r, openErr := git.PlainOpen(dir); openErr == nil {
			return r, nil
		}

		return nil, fmt.Errorf("the mirror of %s: %s is in the way and is no repository (remove it): %w", source.Redact(url), dir, err)
	}

	return git.PlainOpen(dir)
}

// peel returns the commit a tag or a commit hash names.
func peel(r *git.Repository, h plumbing.Hash) (plumbing.Hash, error) {
	if tag, err := r.TagObject(h); err == nil {
		c, err := tag.Commit()
		if err != nil {
			return plumbing.ZeroHash, err
		}

		return c.Hash, nil
	}

	c, err := r.CommitObject(h)
	if err != nil {
		return plumbing.ZeroHash, err
	}

	return c.Hash, nil
}

// tagCommits returns the tags of the repository that start with prefix and
// the commits they name.
func tagCommits(r *git.Repository, prefix string) ([]Tag, error) {
	iter, err := r.Tags()
	if err != nil {
		return nil, err
	}

	var out []Tag

	err = iter.ForEach(func(ref *plumbing.Reference) error {
		name := ref.Name().Short()
		if !strings.HasPrefix(name, prefix) {
			return nil
		}

		commit, err := peel(r, ref.Hash())
		if err != nil {
			return nil //nolint:nilerr // a tag of something that is not a commit is not a version
		}

		out = append(out, Tag{Name: name, Commit: commit.String()})

		return nil
	})

	return out, err
}

// errNoTag is the error of a tag a repository does not have. An error of
// reading a tag that is there is another one, also when it is a file that
// is missing.
var errNoTag = errors.New("no such tag")

// tagCommit returns the commit of the tag name. The error matches errNoTag
// when the repository has no such tag, and only then.
func tagCommit(r *git.Repository, name string) (string, error) {
	// go-git joins the name to refs/tags as a path: "../heads/main" would
	// be a branch, which moves.
	if !fs.ValidPath(name) {
		return "", fmt.Errorf("%w: %q is no name of a tag", errNoTag, name)
	}

	ref, err := r.Tag(name)
	if errors.Is(err, git.ErrTagNotFound) {
		return "", fmt.Errorf("%w: %q", errNoTag, name)
	}

	if err != nil {
		return "", err
	}

	commit, err := peel(r, ref.Hash())
	if err != nil {
		return "", fmt.Errorf("it names no commit: %w", err)
	}

	return commit.String(), nil
}

// followHead points HEAD of the mirror r where its origin advertises its
// HEAD. A mirror takes HEAD at its clone only, and a registry is read at
// HEAD (headCommit): without this a renamed default branch would be read at
// the old branch while it is kept, and not at all once it is deleted. An
// origin that advertises no HEAD leaves it as it is.
func followHead(ctx context.Context, r *git.Repository, auth transport.AuthMethod, proxyOpts transport.ProxyOptions) error {
	origin, err := r.Remote("origin")
	if err != nil {
		return err
	}

	refs, err := origin.ListContext(ctx, &git.ListOptions{Auth: auth, ProxyOptions: proxyOpts})
	if err != nil {
		return err
	}

	for _, ref := range refs {
		if ref.Name() != plumbing.HEAD {
			continue
		}

		switch ref.Type() {
		case plumbing.SymbolicReference:
			return r.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, ref.Target()))
		case plumbing.HashReference:
			return r.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, ref.Hash()))
		case plumbing.InvalidReference:
		}
	}

	return nil
}

// fetchMirror fetches the existing mirror in dir from url within budget,
// and makes its HEAD follow that of the origin (updateMirror).
func fetchMirror(
	ctx context.Context,
	url, dir string,
	auth transport.AuthMethod,
	proxyOpts transport.ProxyOptions,
	budget *mirrorBudget,
) (*git.Repository, error) {
	r, err := boundedRepo(dir, budget)
	if err != nil {
		return nil, err
	}

	err = r.FetchContext(ctx, &git.FetchOptions{
		RemoteName:   "origin",
		RefSpecs:     []config.RefSpec{"+refs/*:refs/*"},
		Auth:         auth,
		Prune:        true,
		Force:        true,
		Tags:         git.AllTags,
		ProxyOptions: proxyOpts,
	})

	switch {
	case budget.wasExceeded():
		budget.closeFiles()
		removeTempPacks(dir)

		return nil, fmt.Errorf("git fetch %s: %w", source.Redact(url), budget.err())
	case err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate):
		return nil, fmt.Errorf("git fetch %s: %w", source.Redact(url), err)
	}

	m, err := git.PlainOpen(dir)
	if err != nil {
		return nil, err
	}

	if err := followHead(ctx, m, auth, proxyOpts); err != nil {
		return nil, fmt.Errorf("git ls-remote %s: %w", source.Redact(url), err)
	}

	return m, nil
}

// headCommit returns the commit of HEAD.
func headCommit(r *git.Repository) (string, error) {
	ref, err := r.Head()
	if err != nil {
		return "", err
	}

	commit, err := peel(r, ref.Hash())
	if err != nil {
		return "", err
	}

	return commit.String(), nil
}

// readTreeDir reads the regular files of the directory dir of the tree of a
// commit, as writeTree writes them: within the limits given, without a
// file whose name this machine can't hold, which skip records and a
// directory that holds one fails on (TreeFS). A directory the tree does
// not have has no files.
func readTreeDir(r *git.Repository, commit, dir string, limits Limits, skip *skippedNames) (fs.FS, error) {
	tree, err := commitDir(r, commit, dir)
	if err != nil || tree == nil {
		return fstest.MapFS{}, err
	}

	files := fstest.MapFS{}
	budget := &treeBudget{limits: limits}

	err = tree.Files().ForEach(func(file *object.File) error {
		if file.Mode != filemode.Regular && file.Mode != filemode.Executable {
			return nil
		}

		name := path.Join(dir, file.Name)

		if err := budget.file(name, file.Size); err != nil {
			return err
		}

		if skip.skip(name) {
			return nil
		}

		rd, err := file.Reader()
		if err != nil {
			return err
		}

		data, err := io.ReadAll(budget.reader(name, rd))
		closeErr := rd.Close()

		if err := cmp.Or(err, closeErr); err != nil {
			return err
		}

		files[path.Clean(name)] = &fstest.MapFile{Data: data, Mode: 0o644}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return withSkipped(files, skip.sorted()), nil
}

// commitDir is the tree of the directory dir of a commit, nil when the
// commit has no such directory.
func commitDir(r *git.Repository, commit, dir string) (*object.Tree, error) {
	h, err := commitHash(commit)
	if err != nil {
		return nil, err
	}

	c, err := r.CommitObject(h)
	if err != nil {
		return nil, err
	}

	tree, err := c.Tree()
	if err != nil || dir == "." {
		return tree, err
	}

	tree, err = tree.Tree(dir)
	if errors.Is(err, object.ErrDirectoryNotFound) {
		return nil, nil
	}

	return tree, err
}

// writeTree writes the regular files of the tree of a commit into dir,
// through an os.Root (as an archive of the commit would be extracted:
// links and submodules are not part of a module), within the limits given.
// A file whose name this machine can't hold is not written; skip records
// it.
func writeTree(r *git.Repository, commit, dir string, limits Limits, skip *skippedNames) error {
	h, err := commitHash(commit)
	if err != nil {
		return err
	}

	c, err := r.CommitObject(h)
	if err != nil {
		return err
	}

	tree, err := c.Tree()
	if err != nil {
		return err
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck // the files are closed one by one

	budget := &treeBudget{limits: limits}

	return tree.Files().ForEach(func(file *object.File) error {
		if file.Mode != filemode.Regular && file.Mode != filemode.Executable {
			return nil
		}

		if err := budget.file(file.Name, file.Size); err != nil {
			return err
		}

		if skip.skip(file.Name) {
			return nil
		}

		rd, err := file.Reader()
		if err != nil {
			return err
		}

		err = writeEntry(root, path.Clean(file.Name), budget.reader(file.Name, rd))
		closeErr := rd.Close()

		return cmp.Or(err, closeErr)
	})
}
