// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/bacanoo-io/norca/rigger/source"
)

// A host that keeps registries for a long time (a server,
// design/rig-integration.md 4.5) syncs a registry when someone asks for it,
// and reads it at the commit of that sync until the next one: Sync fetches,
// Checkout and TagsAt read the mirror as it is and fetch only when it lacks
// the commit (a mirror made on another server, or before a restart).

// ErrNoCommit is the error of a commit that the repository does not have,
// also after a fetch.
var ErrNoCommit = errors.New("the repository has no such commit")

// errCommit is the error of what should be the full hash of a commit and
// is none.
var errCommit = errors.New("not the full hash of a commit")

// commitHash returns the hash go-git looks a commit up by. go-git reads
// repositories of SHA-1, and its hash keeps the first twenty bytes of a
// text: forty hex digits and more after them would name the commit of the
// forty. So the text is the hash only when the hash reads back as the text.
func commitHash(commit string) (plumbing.Hash, error) {
	h := plumbing.NewHash(commit)
	if h.String() != commit {
		return plumbing.ZeroHash, fmt.Errorf("%w: %q (forty hex digits)", errCommit, commit)
	}

	return h, nil
}

// Sync fetches the mirror of a repository now, also when it was fetched
// earlier in this run, and returns the commit of its default branch. A
// repository on the local file system is read in place.
func (f *Fetcher) Sync(ctx context.Context, repository string) (string, error) {
	r, err := f.refresh(ctx, repository)
	if err != nil {
		return "", err
	}

	commit, err := headCommit(r)
	if err != nil {
		return "", fmt.Errorf("%s: the default branch: %w", repository, err)
	}

	return commit, nil
}

// Mirror makes the mirror of a repository in the cache hold a commit:
// fetched only when the mirror lacks it, like Checkout, without extracting
// its tree. A repository on the local file system is read in place, and
// must hold the commit.
func (f *Fetcher) Mirror(ctx context.Context, repository, commit string) error {
	_, err := f.repoWith(ctx, repository, commit)

	return err
}

// Checkout returns the directory of the tree of a commit of a repository in
// the cache, extracted from the mirror (fetched only when the mirror lacks
// the commit). The directory is absolute and is not changed afterwards.
func (f *Fetcher) Checkout(ctx context.Context, repository, commit string) (string, error) {
	r, err := f.repoWith(ctx, repository, commit)
	if err != nil {
		return "", err
	}

	tree := f.TreeDir(repository, commit)
	if _, ok := f.cachedFS(tree); !ok {
		if err := f.extract(r, commit, tree); err != nil {
			return "", fmt.Errorf("%s %s: %w", source.Redact(repository), commit, err)
		}
	}

	return tree, nil
}

// CachedCheckout returns the directory of the tree of a commit of a
// repository as this fetcher already has it, without fetching anything: the
// tree extracted earlier, else extracted now from the mirror of the
// repository, or from a repository on the local file system in place, when
// it has the commit. ok is false when none has it, and for an address no
// fetch takes.
func (f *Fetcher) CachedCheckout(ctx context.Context, repository, commit string) (dir string, ok bool, err error) {
	if _, err := commitHash(commit); err != nil {
		return "", false, fmt.Errorf("%s: %w", source.Redact(repository), err)
	}

	tree := f.TreeDir(repository, commit)
	if _, ok := f.cachedFS(tree); ok {
		return tree, true, nil
	}

	r, unlock, err := f.openCached(ctx, repository)
	if err != nil || r == nil {
		return "", false, err
	}
	defer unlock()

	if !hasCommit(r, commit) {
		return "", false, nil
	}

	if err := f.extract(r, commit, tree); err != nil {
		return "", false, fmt.Errorf("%s %s: %w", source.Redact(repository), commit, err)
	}

	return tree, true, nil
}

// TaggedFiles calls read with the files of a commit of a repository as
// this fetcher already has the repository, without fetching anything, when
// its tag names that commit: the commit a fetch of the version by its tag
// takes (gitFetch). ok is false, and read is not called, when the
// repository is not there, has no such tag, or the tag names another
// commit or no commit.
//
// The files are those of the whole commit, as an extract of it has them
// (writeTree, TreeFS): regular files, without the names this machine can't
// hold, which a directory that holds one fails on. They are read of the
// objects of git as read opens them, so only what it reads is read, and
// counted against the limits of the fetcher; past them the error is that
// of the limit. read has them under the lock of the mirror, and must not
// keep them.
func (f *Fetcher) TaggedFiles(ctx context.Context, repository, tag, commit string, read func(fs.FS) error) (ok bool, err error) {
	if _, err := commitHash(commit); err != nil {
		return false, fmt.Errorf("%s: %w", source.Redact(repository), err)
	}

	r, unlock, err := f.openCached(ctx, repository)
	if err != nil || r == nil {
		return false, err
	}
	defer unlock()

	at, err := tagCommit(r, tag)

	switch {
	case errors.Is(err, errNoTag), errors.Is(err, errNotCommit), err == nil && at != commit:
		return false, nil
	case err != nil:
		return false, fmt.Errorf("%s: the tag %s: %w", source.Redact(repository), tag, err)
	}

	files, err := newCommitFS(r, commit, f.limits, f.windowsNames)
	if err != nil {
		return false, fmt.Errorf("%s %s: %w", source.Redact(repository), tag, err)
	}
	defer files.close()

	readErr := read(files)
	if err := files.failure(); err != nil {
		return false, fmt.Errorf("%s %s: %w", source.Redact(repository), tag, err)
	}

	return true, readErr
}

// Reaches reports whether commit is the commit from or one before it, in a
// repository as this fetcher already has it, without fetching anything: a
// version a registry had at the commit of a sync is one whose commit the
// sync reaches. It is false when the repository or either commit is not
// there.
func (f *Fetcher) Reaches(ctx context.Context, repository, from, commit string) (bool, error) {
	fromHash, err := commitHash(from)
	if err != nil {
		return false, fmt.Errorf("%s: %w", source.Redact(repository), err)
	}

	wantHash, err := commitHash(commit)
	if err != nil {
		return false, fmt.Errorf("%s: %w", source.Redact(repository), err)
	}

	r, unlock, err := f.openCached(ctx, repository)
	if err != nil || r == nil {
		return false, err
	}
	defer unlock()

	head, err := r.CommitObject(fromHash)
	if err != nil {
		return false, nil //nolint:nilerr // a commit that is not there reaches nothing
	}

	c, err := r.CommitObject(wantHash)
	if err != nil {
		return false, nil //nolint:nilerr // a commit that is not there is reached by nothing
	}

	if c.Hash == head.Hash {
		return true, nil
	}

	in, err := c.IsAncestor(head)
	if err != nil {
		return false, fmt.Errorf("%s: the history of %s: %w", source.Redact(repository), from, err)
	}

	return in, nil
}

// openCached opens a repository as this fetcher has it, without fetching
// it: in place on the local file system, else its mirror, under the lock of
// the mirror, which unlock gives back. It is nil when it is not there, and
// for an address no fetch takes.
func (f *Fetcher) openCached(ctx context.Context, repository string) (_ *git.Repository, unlock func(), err error) {
	if dir, ok := localPath(repository); ok {
		r, err := git.PlainOpen(dir)
		if err != nil {
			return nil, nil, nil //nolint:nilerr // a repository that is not there has nothing
		}

		return r, func() {}, nil
	}

	if _, err := remoteURL(repository); err != nil {
		return nil, nil, nil //nolint:nilerr // an address no fetch takes has nothing
	}

	dir := f.mirrorDir(repository)

	unlock, err = f.repos.lock(ctx, dir)
	if err != nil {
		return nil, nil, err
	}

	r, err := git.PlainOpen(dir)
	if err != nil {
		unlock()

		return nil, nil, nil //nolint:nilerr // a mirror that is not there has nothing
	}

	return r, unlock, nil
}

// TagsAt lists the tags that start with prefix and name the commit or one
// before it in its history: the versions a registry repository had when
// it was synced at that commit. A tag made later on a later commit is not
// among them. The mirror is fetched only when it lacks the commit.
func (f *Fetcher) TagsAt(ctx context.Context, repository, commit, prefix string) ([]Tag, error) {
	r, err := f.repoWith(ctx, repository, commit)
	if err != nil {
		return nil, err
	}

	history, err := ancestors(r, commit)
	if err != nil {
		return nil, err
	}

	tags, err := tagCommits(r, prefix)
	if err != nil {
		return nil, err
	}

	out := tags[:0]

	for _, tag := range tags {
		if history[tag.Commit] {
			out = append(out, tag)
		}
	}

	return out, nil
}

// refresh opens a repository: in place on the local file system, else its
// mirror, fetched now.
func (f *Fetcher) refresh(ctx context.Context, repository string) (*git.Repository, error) {
	if _, ok := localPath(repository); ok {
		return f.openRepo(ctx, repository)
	}

	url, err := remoteURL(repository)
	if err != nil {
		return nil, err
	}

	dir := f.mirrorDir(repository)

	unlock, err := f.repos.lock(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	auth, err := f.auth(ctx, repository, url)
	if err != nil {
		return nil, err
	}

	// Now, also when it could not be reached earlier in the run: a sync
	// is asked for, and the base fetcher of a server lives as long as it.
	r, err := f.updateMirror(ctx, url, dir, auth)
	if err != nil {
		return nil, err
	}

	f.setUpdated(dir)

	return r, nil
}

// missRetry is how long the error of a fetch of what a mirror lacks
// (fetchUnless) is the answer to the next ones of the repository, without
// a dial: on a server, every request of a version of a registry that can't
// be reached would wait for its own dial.
const missRetry = 30 * time.Second

// missedFetch is a fetch of fetchUnless that failed, and when.
type missedFetch struct {
	err error
	at  time.Time
}

// fetchUnless returns the mirror of a repository on a URL fetched now,
// unless it has what has looks for: the fetches of one mirror take turns,
// and a caller that waited for another one's fetch finds what it looks for
// without one of its own. A fetch that failed less than missRetry ago is
// the answer, not dialled again.
func (f *Fetcher) fetchUnless(ctx context.Context, repository string, has func(*git.Repository) bool) (*git.Repository, error) {
	url, err := remoteURL(repository)
	if err != nil {
		return nil, err
	}

	dir := f.mirrorDir(repository)

	unlock, err := f.repos.lock(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if r, err := git.PlainOpen(dir); err == nil && has(r) {
		return r, nil
	}

	f.mu.Lock()
	missed, ok := f.missed[dir]
	f.mu.Unlock()

	if ok && time.Since(missed.at) < missRetry {
		return nil, fmt.Errorf("%w (not fetched again for %s)", missed.err, missRetry)
	}

	auth, err := f.auth(ctx, repository, url)
	if err != nil {
		return nil, err
	}

	r, err := f.updateMirror(ctx, url, dir, auth)

	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case err == nil:
		delete(f.missed, dir)
	case ctx.Err() == nil:
		// Not of the caller, who gave up: of the repository.
		if f.missed == nil {
			f.missed = map[string]missedFetch{}
		}

		f.missed[dir] = missedFetch{err: err, at: time.Now()}
	}

	if err != nil {
		return nil, err
	}

	f.updated[dir] = true

	return r, nil
}

// repoWith opens a repository that has the commit: in place on the local
// file system, else its mirror as it is, fetched once when it is missing or
// lacks the commit. What is not the full hash of a commit is refused
// (errCommit) before anything is opened or fetched.
func (f *Fetcher) repoWith(ctx context.Context, repository, commit string) (*git.Repository, error) {
	if _, err := commitHash(commit); err != nil {
		return nil, fmt.Errorf("%s: %w", source.Redact(repository), err)
	}

	var r *git.Repository

	if dir, ok := localPath(repository); ok {
		local, err := git.PlainOpen(dir)
		if err != nil {
			return nil, fmt.Errorf("git repository %s: %w", dir, err)
		}

		r = local
	} else {
		if _, err := remoteURL(repository); err != nil {
			return nil, err
		}

		if mirror, err := git.PlainOpen(f.mirrorDir(repository)); err == nil {
			r = mirror
		}
	}

	if r == nil || !hasCommit(r, commit) {
		if _, ok := localPath(repository); ok {
			return nil, fmt.Errorf("%s %s: %w", repository, commit, ErrNoCommit)
		}

		fetched, err := f.fetchUnless(ctx, repository, func(r *git.Repository) bool { return hasCommit(r, commit) })
		if err != nil {
			return nil, err
		}

		if !hasCommit(fetched, commit) {
			return nil, fmt.Errorf("%s %s: %w", repository, commit, ErrNoCommit)
		}

		r = fetched
	}

	return r, nil
}

func hasCommit(r *git.Repository, commit string) bool {
	h, err := commitHash(commit)
	if err != nil {
		return false
	}

	c, err := r.CommitObject(h)

	return err == nil && c.Hash.String() == commit
}

// ancestors returns the commit and every commit before it.
func ancestors(r *git.Repository, commit string) (map[string]bool, error) {
	from, err := commitHash(commit)
	if err != nil {
		return nil, err
	}

	iter, err := r.Log(&git.LogOptions{From: from})
	if err != nil {
		return nil, err
	}

	out := map[string]bool{}

	err = iter.ForEach(func(c *object.Commit) error {
		out[c.Hash.String()] = true

		return nil
	})

	return out, err
}
