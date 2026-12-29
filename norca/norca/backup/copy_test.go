// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"filippo.io/age"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/consulkv"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// source is a store that tells of each read, before it answers.
type source struct {
	Destination
	got    []string
	before func(name string) error
	change func(name string, content io.ReadCloser) io.ReadCloser
	open   atomic.Int32 // files that nobody has closed yet
}

func (s *source) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	s.got = append(s.got, key)
	if s.before != nil {
		if err := s.before(path.Base(key)); err != nil {
			return nil, err
		}
	}
	rc, err := s.Destination.Get(ctx, key)
	if err == nil && s.change != nil {
		rc = s.change(path.Base(key), rc)
	}
	if err != nil {
		return nil, err
	}
	s.open.Add(1)
	return struct {
		io.Reader
		io.Closer
	}{rc, closerFunc(func() error {
		s.open.Add(-1)
		return rc.Close()
	})}, nil
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// copyEnv is a signed backup with every object, in an S3 store and in a directory.
type copyEnv struct {
	*testEnv
	record  *structs.BackupRecord
	from    *source
	bucket  string
	folder  string // of the backup in the bucket, with a slash at its end
	trusted string
}

func newCopyEnv(t *testing.T) *copyEnv {
	t.Helper()
	env := newTestEnv(t, 100_000)
	env.deps.SecretStoreKey = func() ([]byte, error) { return bytes.Repeat([]byte{7}, 32), nil }
	kv, err := consulkv.Encode(&consulkv.Export{Bucket: "consul-kv"})
	must.NoError(t, err)
	env.deps.ConsulKV = func(context.Context) ([]byte, error) { return kv, nil }

	key, public := testKey(t)
	cfg := env.config("primary")
	cfg.Signing = &SigningConfig{KeyFile: key}
	m := lead(t, New(cfg, env.deps))
	record, err := m.Save(SaveOptions{})
	must.NoError(t, err)
	must.MapLen(t, 4, record.Destinations[0].Objects)
	dest, err := m.Destination("primary")
	must.NoError(t, err)
	from := &source{Destination: dest}
	t.Cleanup(func() { must.Zero(t, from.open.Load(), must.Sprint("a file of the store is left open")) })
	return &copyEnv{testEnv: env, record: record, from: from, bucket: "bucket-primary",
		folder: "norca/eu/" + record.Path + "/", trusted: public}
}

// options are those of a copy that works.
func (env *copyEnv) options(t *testing.T, dir string) *CopyOptions {
	t.Helper()
	if _, err := os.Stat(dir); err == nil {
		// Those of the tests have the rights that the umask of the computer leaves.
		must.NoError(t, os.Chmod(dir, 0o700)) //nolint:gosec // G302: a directory
	}
	trusted, err := ParseTrustedKeys(env.trusted)
	must.NoError(t, err)
	return &CopyOptions{Dir: dir, Region: "eu", Trusted: trusted, Identities: env.identities(t),
		ReadState: func(io.Reader) error { return nil }}
}

// changeManifest writes the manifest in the store again, without a new signature.
func (env *copyEnv) changeManifest(t *testing.T, change func(*Manifest)) {
	t.Helper()
	var manifest Manifest
	must.NoError(t, json.Unmarshal(env.s3.Object(env.bucket, env.folder+ManifestKey), &manifest))
	change(&manifest)
	buf, err := json.Marshal(&manifest)
	must.NoError(t, err)
	env.s3.PutObject(env.bucket, env.folder+ManifestKey, buf)
}

func (env *copyEnv) damage(t *testing.T, key string) {
	t.Helper()
	data := env.s3.Object(env.bucket, env.folder+key)
	must.NotNil(t, data)
	data[len(data)-1] ^= 1
	env.s3.PutObject(env.bucket, env.folder+key, data)
}

func TestCopyToDirectory(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)

	for _, tc := range []struct {
		name string
		id   string
		dir  func(t *testing.T) string
	}{
		{name: "latest, a new directory", dir: func(t *testing.T) string {
			dir := filepath.Join(t.TempDir(), "a b%20#c")
			must.NoError(t, os.WriteFile(dir+".txt", nil, 0o600)) // only the directory itself has to be empty
			return dir
		}},
		{name: "a long path", dir: func(t *testing.T) string {
			parent := filepath.Join(t.TempDir(), strings.Repeat("a", 200))
			must.NoError(t, os.Mkdir(parent, 0o700))
			return filepath.Join(parent, strings.Repeat("b", 200))
		}},
		{name: "by ID, an empty directory", id: env.record.ID, dir: func(t *testing.T) string { return t.TempDir() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := tc.dir(t)
			opts := env.options(t, dir)
			opts.ID = tc.id
			var archive []byte
			opts.ReadState = func(r io.Reader) (err error) {
				archive, err = io.ReadAll(r)
				return err
			}
			copied, err := CopyToDirectory(t.Context(), env.from, opts)
			must.NoError(t, err)
			must.Eq(t, env.record.ID, copied.Record.ID)
			must.Eq(t, env.record.SignedBy, copied.Record.SignedBy)
			must.NoError(t, copied.SignatureErr)
			must.True(t, bytes.Equal(env.snapshot, archive), must.Sprint("the state was not the one of the backup"))

			// The files have the layout and the content of the store, still encrypted.
			var expected []string
			for _, key := range env.s3.Keys(env.bucket) {
				key = strings.TrimPrefix(key, "norca/eu/")
				expected = append(expected, key)
				content, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(key)))
				must.NoError(t, err)
				must.True(t, bytes.Equal(env.s3.Object(env.bucket, "norca/eu/"+key), content), must.Sprint(key))
			}
			slices.Sort(expected)
			must.Eq(t, expected, files(t, dir))

			// And the copy can be copied: it is a store itself.
			again, err := newDirDestination(&DestinationConfig{Name: "copy", Path: dir, Prefix: "/"}, "")
			must.NoError(t, err)
			_, err = CopyToDirectory(t.Context(), again, env.options(t, filepath.Join(t.TempDir(), "again")))
			must.NoError(t, err)
		})
	}
}

// A name relative to the working directory, as on a command line.
func TestCopyToDirectory_Relative(t *testing.T) {
	env := newCopyEnv(t)
	t.Chdir(t.TempDir())
	_, err := CopyToDirectory(t.Context(), env.from, env.options(t, "copy"))
	must.NoError(t, err)
	must.SliceLen(t, 7, files(t, "copy"))
}

// An older backup is the latest one of its copy.
func TestCopyToDirectory_NotTheLatest(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	env.s3.PutObject(env.bucket, "norca/eu/"+LatestKey, []byte(`{"id":"20200101T000000Z-1"}`))
	opts := env.options(t, t.TempDir())
	opts.ID = env.record.ID
	_, err := CopyToDirectory(t.Context(), env.from, opts)
	must.NoError(t, err)

	dest, err := newDirDestination(&DestinationConfig{Name: "copy", Path: opts.Dir, Prefix: "/"}, "")
	must.NoError(t, err)
	id, err := ReadLatest(t.Context(), dest)
	must.NoError(t, err)
	must.Eq(t, env.record.ID, id)
}

// A backup without a signature is copied when nobody asks for one, and the signature goes along
// also when it was not checked.
func TestCopyToDirectory_Unchecked(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	opts := env.options(t, t.TempDir())
	opts.Trusted = nil
	copied, err := CopyToDirectory(t.Context(), env.from, opts)
	must.NoError(t, err)
	must.Eq(t, "", copied.Record.SignedBy)
	must.SliceContains(t, files(t, opts.Dir), env.record.Path+"/"+SignatureKey)

	must.NoError(t, env.from.DeletePrefix(t.Context(), env.record.Path+"/"+SignatureKey))
	opts.Dir = t.TempDir()
	copied, err = CopyToDirectory(t.Context(), env.from, opts)
	must.NoError(t, err)
	must.NoError(t, copied.SignatureErr)
	must.SliceNotContains(t, files(t, opts.Dir), env.record.Path+"/"+SignatureKey)
}

// S3 does not say that a file is missing to a login that can't list the bucket: it refuses it, as
// one that is there and must not be read. That is no error as long as nobody asks for the
// signature, and the answer is there before the download.
func TestCopyToDirectory_SignatureNotReadable(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	opts := env.options(t, t.TempDir())
	trusted := opts.Trusted
	refused := errors.New("access denied")
	before := func(name string) error {
		if name == SignatureKey {
			return refused
		}
		return nil
	}
	env.from.before = before
	objects := func() int {
		return len(slices.DeleteFunc(env.from.got, func(key string) bool { return path.Ext(key) != ".age" }))
	}

	_, err := CopyToDirectory(t.Context(), env.from, opts)
	must.ErrorIs(t, err, refused)
	must.ErrorContains(t, err, "failed to read the signature")
	must.Zero(t, objects())

	opts.Trusted = nil
	ctx, cancel := context.WithCancel(t.Context())
	env.from.before = func(name string) error {
		if name == SignatureKey {
			cancel()
			return ctx.Err()
		}
		return nil
	}
	_, err = CopyToDirectory(ctx, env.from, opts)
	must.ErrorIs(t, err, context.Canceled)
	must.Zero(t, objects())
	must.SliceEmpty(t, files(t, opts.Dir))

	env.from.before = before
	copied, err := CopyToDirectory(t.Context(), env.from, opts)
	must.NoError(t, err)
	must.ErrorIs(t, copied.SignatureErr, refused)
	must.SliceNotContains(t, files(t, opts.Dir), env.record.Path+"/"+SignatureKey)

	// The copy says of itself that nobody signed it.
	again, err := newDirDestination(&DestinationConfig{Name: "copy", Path: opts.Dir, Prefix: "/"}, "")
	must.NoError(t, err)
	_, err = ReadRecord(t.Context(), again, env.record.ID, trusted)
	must.ErrorContains(t, err, "it is not signed")
}

// Whatever is wrong with a backup, nothing of it is left, and nothing was written elsewhere.
func TestCopyToDirectory_Refused(t *testing.T) {
	ci.Parallel(t)
	other, err := age.GenerateX25519Identity()
	must.NoError(t, err)
	otherIDs, err := ParseIdentities(other.String())
	must.NoError(t, err)
	_, otherPublic := testKey(t)
	otherKeys, err := ParseTrustedKeys(otherPublic)
	must.NoError(t, err)

	unsigned := func(change func(*Manifest)) func(*testing.T, *copyEnv, *CopyOptions) {
		return func(t *testing.T, env *copyEnv, opts *CopyOptions) {
			opts.Trusted = nil
			env.changeManifest(t, change)
		}
	}
	object := func(name, key string) func(*testing.T, *copyEnv, *CopyOptions) {
		return unsigned(func(m *Manifest) { m.Objects[name] = &ManifestObject{Key: key, Size: 1, SHA256: "00"} })
	}
	damaged := func(key string) func(*testing.T, *copyEnv, *CopyOptions) {
		return func(t *testing.T, env *copyEnv, _ *CopyOptions) { env.damage(t, key) }
	}
	missing := func(key string) func(*testing.T, *copyEnv, *CopyOptions) {
		return func(t *testing.T, env *copyEnv, _ *CopyOptions) {
			must.NoError(t, env.from.DeletePrefix(t.Context(), env.record.Path+"/"+key))
		}
	}
	// encrypted puts something else in the place of an object, as nobody but the restore notices.
	encrypted := func(name string) func(*testing.T, *copyEnv, *CopyOptions) {
		return func(t *testing.T, env *copyEnv, opts *CopyOptions) {
			var buf bytes.Buffer
			w, err := age.Encrypt(&buf, env.identity.Recipient())
			must.NoError(t, err)
			_, err = w.Write([]byte("something else"))
			must.NoError(t, err)
			must.NoError(t, w.Close())
			unsigned(func(m *Manifest) {
				sum := sha256.Sum256(buf.Bytes())
				o := m.Objects[name]
				o.Size, o.SHA256 = int64(buf.Len()), hex.EncodeToString(sum[:])
				env.s3.PutObject(env.bucket, env.folder+o.Key, buf.Bytes())
			})(t, env, opts)
		}
	}
	latest := func(id string) func(*testing.T, *copyEnv, *CopyOptions) {
		return func(t *testing.T, env *copyEnv, _ *CopyOptions) {
			buf, err := json.Marshal(&Latest{ID: id, Path: "../../evil/"})
			must.NoError(t, err)
			env.s3.PutObject(env.bucket, "norca/eu/"+LatestKey, buf)
		}
	}

	const any = -1
	for name, tc := range map[string]struct {
		change func(*testing.T, *copyEnv, *CopyOptions)
		err    string

		// objects is how many reads of objects there were before the error; any does not matter.
		objects int
	}{
		"another identity": {
			change: func(_ *testing.T, _ *copyEnv, o *CopyOptions) { o.Identities = otherIDs },
			err:    "the age identity does not match", objects: 1, // its header
		},
		"another key": {
			change: func(_ *testing.T, _ *copyEnv, o *CopyOptions) { o.Trusted = otherKeys },
			err:    "no trusted key signed it",
		},
		"no signature": {change: missing(SignatureKey), err: "it is not signed"},
		"changed after the signature": {
			change: func(t *testing.T, env *copyEnv, _ *CopyOptions) {
				env.changeManifest(t, func(m *Manifest) { m.RaftIndex++ })
			},
			err: "its manifest was changed after it was signed",
		},
		"another region": {
			change: func(_ *testing.T, _ *copyEnv, o *CopyOptions) { o.Region = "us" },
			err:    `is of region "eu", not "us"`,
		},
		"a newer Norca": {
			change: unsigned(func(m *Manifest) { m.NorcaVersion = "99.0.0" }),
			err:    "can't be restored by the older Norca",
		},
		"no backup":        {change: latest("20200101T000000Z-1"), err: "backup 20200101T000000Z-1 not found"},
		"no latest backup": {change: func(t *testing.T, env *copyEnv, _ *CopyOptions) { env.from.Destination = emptyStore(t) }, err: "latest.json"},
		"no manifest":      {change: missing(ManifestKey), err: "not found"},
		"no state":         {change: unsigned(func(m *Manifest) { delete(m.Objects, structs.BackupObjectState) }), err: "has no state object"},
		"no checksum": {
			change: unsigned(func(m *Manifest) { m.Objects[structs.BackupObjectKeyring].SHA256 = "" }),
			err:    "does not say the checksum and the size of its keyring object",
		},
		"no size": {
			change: unsigned(func(m *Manifest) { m.Objects[structs.BackupObjectKeyring].Size = 0 }),
			err:    "does not say the checksum and the size of its keyring object",
		},
		"damaged state":             {change: damaged(StateKey), err: "failed to download the state", objects: any},
		"damaged keyring":           {change: damaged(KeyringKey), err: "failed to read the keyring of", objects: any},
		"damaged secret store key":  {change: damaged(SecretStoreKeyKey), err: "failed to read the secret store key of", objects: any},
		"damaged Consul KV":         {change: damaged(ConsulKVKey), err: "failed to read the Consul KV of", objects: any},
		"not a keyring":             {change: encrypted(structs.BackupObjectKeyring), err: "invalid keyring object", objects: any},
		"not a secret store key":    {change: encrypted(structs.BackupObjectSecretStoreKey), err: "invalid secret store key object", objects: any},
		"not a Consul KV":           {change: encrypted(structs.BackupObjectConsulKV), err: "failed to read the Consul KV of", objects: any},
		"no keyring in the store":   {change: missing(KeyringKey), err: "object not found", objects: any},
		"no state in the store":     {change: missing(StateKey), err: "object not found", objects: any},
		"another checksum":          {change: unsigned(func(m *Manifest) { m.Objects[structs.BackupObjectKeyring].SHA256 = "00" }), err: "checksum mismatch", objects: any},
		"the state of another time": {change: unsigned(func(m *Manifest) { m.RaftIndex++ }), err: "is not the one its manifest describes", objects: any},
		"a state that can't be read": {
			change: func(_ *testing.T, _ *copyEnv, o *CopyOptions) {
				o.ReadState = func(io.Reader) error { return errors.New("not a state") }
			},
			err: "not a state", objects: any,
		},

		"a huge manifest": {
			change: func(_ *testing.T, env *copyEnv, _ *CopyOptions) {
				content := env.s3.Object(env.bucket, env.folder+ManifestKey)
				env.s3.PutObject(env.bucket, env.folder+ManifestKey, append(content, bytes.Repeat([]byte{' '}, maxHeldSize)...))
			},
			err: "manifest.json is too large",
		},

		// Names that lead out of the directory, on every system.
		"key up":            {change: object(structs.BackupObjectKeyring, "../../../../../evil"), err: `invalid object "keyring"`},
		"key up, backslash": {change: object(structs.BackupObjectKeyring, `..\..\..\..\..\evil`), err: `invalid object "keyring"`},
		"absolute key":      {change: object(structs.BackupObjectKeyring, "/evil"), err: `invalid object "keyring"`},
		"key with a drive":  {change: object(structs.BackupObjectKeyring, `C:\evil`), err: `invalid object "keyring"`},
		"device as key":     {change: object(structs.BackupObjectKeyring, "NUL"), err: `invalid object "keyring"`},
		"stream as key":     {change: object(structs.BackupObjectKeyring, "keyring.age:evil"), err: `invalid object "keyring"`},
		"name up":           {change: object("../evil", "../evil"), err: `invalid object "../evil"`},
		"manifest as key":   {change: object(structs.BackupObjectManifest, ManifestKey), err: `invalid object "manifest"`},
		"latest up":         {change: latest("../../evil"), err: `invalid backup ID "../../evil"`},
		"latest, a device":  {change: latest("20200101T000000Z-1/NUL"), err: "invalid backup ID"},
		"another ID":        {change: unsigned(func(m *Manifest) { m.ID = "../../evil" }), err: `has ID "../../evil"`},
	} {
		for _, exists := range []bool{false, true} {
			t.Run(name+map[bool]string{false: ", new", true: ", empty"}[exists], func(t *testing.T) {
				ci.Parallel(t)
				env := newCopyEnv(t)
				parent := t.TempDir()
				dir := filepath.Join(parent, "a", "copy")
				must.NoError(t, os.Mkdir(filepath.Dir(dir), 0o700))
				if exists {
					must.NoError(t, os.Mkdir(dir, 0o700))
				}
				opts := env.options(t, dir)
				tc.change(t, env, opts)

				copied, err := CopyToDirectory(t.Context(), env.from, opts)
				must.ErrorContains(t, err, tc.err)
				must.Nil(t, copied)
				must.StrNotContains(t, err.Error(), env.identity.String())

				if exists {
					must.NoError(t, os.Remove(dir), must.Sprint("the directory is not empty as before"))
				}
				must.NoError(t, os.Remove(filepath.Dir(dir)), must.Sprint("something is left"))
				must.SliceEmpty(t, files(t, parent))

				if tc.objects != any {
					got := slices.DeleteFunc(env.from.got, func(key string) bool { return path.Ext(key) != ".age" })
					must.SliceLen(t, tc.objects, got)
				}
			})
		}
	}
}

func emptyStore(t *testing.T) Destination {
	d, _ := testDirDestination(t)
	return d
}

// A directory with anything in it is refused before the store is asked, and is left as it is.
func TestCopyToDirectory_NotEmpty(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	for name, prepare := range map[string]func(dir string) error{
		"a file":      func(dir string) error { return os.WriteFile(filepath.Join(dir, "note.txt"), nil, 0o600) },
		"a directory": func(dir string) error { return os.Mkdir(filepath.Join(dir, "note.txt"), 0o700) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			must.NoError(t, prepare(dir))
			env.from.got = nil
			_, err := CopyToDirectory(t.Context(), env.from, env.options(t, dir))
			must.ErrorContains(t, err, `must be new or empty, but it has "note.txt"`)
			must.SliceEmpty(t, env.from.got)
			_, err = os.Stat(filepath.Join(dir, "note.txt"))
			must.NoError(t, err)
		})
	}

	// The path of a file, and one in a directory that is not there.
	file := filepath.Join(t.TempDir(), "file")
	must.NoError(t, os.WriteFile(file, []byte("x"), 0o600))
	none := filepath.Join(t.TempDir(), "none")
	env.from.got = nil
	for dir, expected := range map[string]string{
		file:                        file + " is not a directory",
		filepath.Join(file, "copy"): "not a directory",
		filepath.Join(none, "copy"): none + ":", // which one is missing
	} {
		_, err := CopyToDirectory(t.Context(), env.from, env.options(t, dir))
		must.ErrorContains(t, err, expected)
		must.SliceEmpty(t, env.from.got)
	}
	content, err := os.ReadFile(file)
	must.NoError(t, err)
	must.Eq(t, "x", string(content))
}

// Until the last file is written the copy is no backup: neither as the latest one nor by its ID.
// So a run that was killed leaves nothing that a restore would take.
func TestCopyToDirectory_CompleteAtTheEnd(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	opts := env.options(t, t.TempDir())
	copied, err := newDirDestination(&DestinationConfig{Name: "copy", Path: opts.Dir, Prefix: "/"}, "")
	must.NoError(t, err)
	checks := 0
	check := func() {
		checks++
		_, err := ReadRecord(context.Background(), copied, env.record.ID, nil)
		must.ErrorIs(t, err, ErrNotFound)
	}
	env.from.before = func(string) error {
		check()
		return nil
	}
	opts.ReadState = func(r io.Reader) error {
		check()
		must.SliceLen(t, 4, files(t, opts.Dir)) // all objects, and nothing that says so
		return nil
	}
	_, err = CopyToDirectory(t.Context(), env.from, opts)
	must.NoError(t, err)
	must.Greater(t, 6, checks)
	_, err = ReadRecord(t.Context(), copied, env.record.ID, nil)
	must.NoError(t, err)
}

// An end in the middle leaves the directory as it was, and a second run works.
func TestCopyToDirectory_Stopped(t *testing.T) {
	ci.Parallel(t)
	for _, name := range []string{StateKey, KeyringKey, SignatureKey, LatestKey, ManifestKey} {
		for _, how := range []string{"no write", "interrupt"} {
			t.Run(name+", "+how, func(t *testing.T) {
				ci.Parallel(t)
				env := newCopyEnv(t)
				opts := env.options(t, t.TempDir())
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				// A directory in the place of the file: writing it fails, as on a full disk.
				obstacle := filepath.Join(opts.Dir, filepath.FromSlash(env.record.Path), name)
				if name == LatestKey {
					obstacle = filepath.Join(opts.Dir, name)
				}
				stop := func() {
					if how == "interrupt" {
						cancel()
						return
					}
					must.NoError(t, os.Mkdir(obstacle, 0o700))
				}
				identityRead := false
				inTheCopyOnly := slices.Contains([]string{SignatureKey, LatestKey, ManifestKey}, name)
				env.from.before = func(got string) error {
					if got == name && !inTheCopyOnly {
						if name == StateKey && !identityRead {
							identityRead = true // the first read is for the header only
							return nil
						}
						stop()
					}
					return nil
				}
				if inTheCopyOnly { // they are written after the check
					opts.ReadState = func(io.Reader) error {
						stop()
						return nil
					}
				}

				opts.ID = env.record.ID
				_, err := CopyToDirectory(ctx, env.from, opts)
				must.Error(t, err)
				if how == "interrupt" {
					must.ErrorIs(t, err, context.Canceled)
				} else {
					must.ErrorContains(t, err, "failed to write")
					for p := obstacle; p != opts.Dir; p = filepath.Dir(p) {
						must.NoError(t, os.Remove(p), must.Sprint("something is left beside the obstacle"))
					}
				}
				entries, err := os.ReadDir(opts.Dir)
				must.NoError(t, err)
				must.SliceEmpty(t, entries)

				env.from.before = nil
				opts.ReadState = func(io.Reader) error { return nil }
				_, err = CopyToDirectory(t.Context(), env.from, opts)
				must.NoError(t, err)
			})
		}
	}
}

// What was made before by somebody else is not removed: here by another run that began at the
// same time.
func TestCopyToDirectory_TwoRuns(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	opts := env.options(t, t.TempDir())
	env.from.before = func(name string) error {
		if name == ManifestKey {
			env.from.before = nil
			_, err := CopyToDirectory(t.Context(), env.from, env.options(t, opts.Dir))
			must.NoError(t, err)
		}
		return nil
	}
	_, err := CopyToDirectory(t.Context(), env.from, opts)
	must.ErrorContains(t, err, "can't copy a backup into")
	must.SliceLen(t, 7, files(t, opts.Dir))

	// The other run may copy a backup of another year.
	opts = env.options(t, t.TempDir())
	other := filepath.Join(opts.Dir, "2031")
	env.from.before = func(name string) error {
		if name == ManifestKey {
			must.NoError(t, os.Mkdir(other, 0o700))
		}
		return nil
	}
	_, err = CopyToDirectory(t.Context(), env.from, opts)
	must.ErrorContains(t, err, `it must be new or empty, but it has "2031"`)
	must.NoError(t, os.Remove(other))
	must.NoError(t, os.Remove(opts.Dir), must.Sprint("something of this run is left"))
}

// What somebody else puts into the directory, as a second run, stays there. Nobody is told to
// delete it.
func TestCopyToDirectory_OthersFile(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	opts := env.options(t, filepath.Join(t.TempDir(), "copy"))
	opts.ReadState = func(io.Reader) error {
		must.NoError(t, os.WriteFile(filepath.Join(opts.Dir, "other"), nil, 0o600))
		return errors.New("not a state")
	}
	_, err := CopyToDirectory(t.Context(), env.from, opts)
	must.ErrorContains(t, err, "not a state")
	must.StrNotContains(t, err.Error(), "delete")
	entries, err := os.ReadDir(opts.Dir)
	must.NoError(t, err)
	must.Len(t, 1, entries)
	must.Eq(t, "other", entries[0].Name())
}

// backupOfOthers makes another backup of the same year in a directory, and a file beside it. It
// returns what is in them.
func (env *copyEnv) backupOfOthers(t *testing.T, dir string) map[string]string {
	t.Helper()
	year, _, _ := strings.Cut(env.record.Path, "/")
	others := map[string]string{
		year + "/00/00/20260102T000000Z-1/" + ManifestKey: "a manifest", // never the day of our own
		"of somebody else.txt":                            "a note",
	}
	for name, content := range others {
		file := filepath.Join(dir, filepath.FromSlash(name))
		must.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
		must.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	}
	return others
}

// contents returns the files below a directory with what is in them.
func contents(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	for _, name := range files(t, dir) {
		content, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		must.NoError(t, err)
		out[name] = string(content)
	}
	return out
}

// While the backup is downloaded the path of the directory can begin to lead to another one: a disk
// is mounted there, or a link is changed. Nothing there is changed or removed, also when it has a
// copy of the same backup, and a copy that is not where the user wants it is none.
func TestCopyToDirectory_LeadsElsewhere(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	for name, tc := range map[string]struct {
		at      string // the file of the store before which it happens
		damaged bool
		err     string
	}{
		"before the first file":    {at: ManifestKey, err: "it leads to another directory now"},
		"while it is copied":       {at: KeyringKey, err: "it leads to another directory now"},
		"with an error after it":   {at: KeyringKey, damaged: true, err: "not a state"},
		"before both and an error": {at: ManifestKey, damaged: true, err: "not a state"},
	} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			before, after, dir := filepath.Join(base, "before"), filepath.Join(base, "after"), filepath.Join(base, "dir")
			must.NoError(t, os.Mkdir(before, 0o700))
			_, err := CopyToDirectory(t.Context(), env.from, env.options(t, after))
			must.NoError(t, err)
			env.backupOfOthers(t, after)
			// Whoever writes one of these again is noticed.
			mark := filepath.Join(after, filepath.FromSlash(env.record.Path), KeyringKey)
			must.NoError(t, os.WriteFile(mark, []byte("the file that was there"), 0o600))
			expected := contents(t, after)

			link(t, before, dir)
			opts := env.options(t, dir)
			env.from.before = func(got string) error {
				if got == tc.at {
					env.from.before = nil
					must.NoError(t, os.Remove(dir))
					link(t, after, dir)
				}
				return nil
			}
			if tc.damaged {
				opts.ReadState = func(io.Reader) error { return errors.New("not a state") }
			}
			_, err = CopyToDirectory(t.Context(), env.from, opts)
			must.ErrorContains(t, err, tc.err)
			must.StrNotContains(t, err.Error(), "delete")
			must.StrNotContains(t, err.Error(), "empty directory") // it was there before
			must.Eq(t, expected, contents(t, after))
			entries, err := os.ReadDir(before)
			must.NoError(t, err)
			must.SliceEmpty(t, entries, must.Sprint("something of this run is left"))
		})
	}
}

// Another program can write into the directory during the copy, as rsync does with the backups of
// a whole store. Its files stay, whatever their names are, and those of this run go.
func TestCopyToDirectory_OthersBackup(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	for name, tc := range map[string]struct {
		file string // that others write too, which this run has not written yet
		err  string
	}{
		"an error":              {file: LatestKey, err: "not a state"},
		"latest.json":           {file: LatestKey, err: LatestKey + ": it is there already"},
		"the manifest":          {file: env.record.Path + "/" + ManifestKey, err: ManifestKey + ": it is there already"},
		"the same backup":       {file: env.record.Path + "/" + SignatureKey, err: SignatureKey + ": it is there already"},
		"a file beside our own": {file: env.record.Path + "/note.txt", err: "not a state"},
	} {
		t.Run(name, func(t *testing.T) {
			opts := env.options(t, filepath.Join(t.TempDir(), "copy"))
			var expected map[string]string
			opts.ReadState = func(io.Reader) error {
				expected = env.backupOfOthers(t, opts.Dir)
				expected[tc.file] = "of somebody else"
				must.NoError(t, os.WriteFile(filepath.Join(opts.Dir, filepath.FromSlash(tc.file)), []byte("of somebody else"), 0o600))
				if tc.err == "not a state" {
					return errors.New(tc.err)
				}
				return nil
			}
			_, err := CopyToDirectory(t.Context(), env.from, opts)
			must.ErrorContains(t, err, tc.err)
			must.StrNotContains(t, err.Error(), "delete")
			must.Eq(t, expected, contents(t, opts.Dir))
		})
	}
}

// A directory that somebody makes after the check is not used: nobody has looked at its rights.
func TestCopyToDirectory_AppearsAfterTheCheck(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	opts := env.options(t, filepath.Join(t.TempDir(), "copy"))
	env.from.before = func(name string) error {
		if name == ManifestKey {
			must.NoError(t, os.Mkdir(opts.Dir, 0o700))
			openToAll(t, opts.Dir)
		}
		return nil
	}
	_, err := CopyToDirectory(t.Context(), env.from, opts)
	must.ErrorContains(t, err, "can't copy a backup into "+opts.Dir)
	must.ErrorIs(t, err, fs.ErrExist)
	entries, err := os.ReadDir(opts.Dir)
	must.NoError(t, err, must.Sprint("the directory of somebody else was removed"))
	must.SliceEmpty(t, entries)
}

// When a file can't be removed after an error, the error says where it is and what to do. It never
// says to delete the directory of the user, or something where its path leads to by then.
func TestCopyToDirectory_NotRemoved(t *testing.T) {
	ci.Parallel(t)
	for _, name := range []string{"empty", "new", "elsewhere"} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			env := newCopyEnv(t)
			base := t.TempDir()
			dir := filepath.Join(base, "copy")
			held := dir
			switch name {
			case "empty":
				must.NoError(t, os.Mkdir(dir, 0o700))
			case "elsewhere":
				held = filepath.Join(base, "held")
				must.NoError(t, os.Mkdir(held, 0o700))
				link(t, held, dir)
			}
			opts := env.options(t, dir)
			var left []string
			opts.ReadState = func(r io.Reader) error {
				_, err := io.Copy(io.Discard, r) // the last file of the copy is open now
				must.NoError(t, err)
				for _, p := range keepFiles(t, filepath.Join(held, filepath.FromSlash(env.record.Path), KeyringKey)) {
					if name == "elsewhere" {
						p, err = filepath.Rel(held, p)
						must.NoError(t, err)
					}
					left = append(left, quoted(p))
				}
				if name == "elsewhere" {
					must.NoError(t, os.Remove(dir))
					link(t, t.TempDir(), dir)
				}
				return errors.New("not a state")
			}
			_, err := CopyToDirectory(t.Context(), env.from, opts)
			must.ErrorContains(t, err, "not a state; before the next run delete "+strings.Join(left, " and ")+
				map[bool]string{true: " in the directory that was at " + quoted(dir) + " when this run began"}[name == "elsewhere"]+
				", which this run could not remove: ")
		})
	}
}

// After an interrupt a write can go on for long, as to a slow disk. The files are removed as soon
// as it has ended.
func TestCopyToDirectory_SlowWrite(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	first := env.options(t, t.TempDir())
	_, err := CopyToDirectory(t.Context(), env.from, first)
	must.NoError(t, err)
	opts := env.options(t, t.TempDir())

	// The time of this test only goes on while everything waits. So its store is a directory.
	synctest.Test(t, func(t *testing.T) {
		from, err := newDirDestination(&DestinationConfig{Name: "from", Path: first.Dir, Prefix: "/"}, "")
		must.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		slow := &source{Destination: from, change: func(name string, rc io.ReadCloser) io.ReadCloser {
			if name != KeyringKey {
				return rc
			}
			return struct {
				io.Reader
				io.Closer
			}{io.MultiReader(readerFunc(func([]byte) (int, error) {
				cancel()
				time.Sleep(3 * hangTime)
				return 0, io.EOF
			}), rc), rc}
		}}
		start := time.Now()
		_, err = CopyToDirectory(ctx, slow, opts)
		must.Less(t, cleanupTimeout, time.Since(start), must.Sprint("it waited longer than the write"))
		must.ErrorContains(t, err, "does not answer")
		must.ErrorIs(t, err, context.Canceled)
		must.StrNotContains(t, err.Error(), "delete")
		must.SliceEmpty(t, files(t, opts.Dir))
		must.NoError(t, os.Remove(opts.Dir), must.Sprint("something is left"))
	})
}

// A write to a network disk whose server is gone does not end. The command does, and says that it
// does not know what is left.
func TestCopyToDirectory_HangingWrite(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	first := env.options(t, t.TempDir())
	_, err := CopyToDirectory(t.Context(), env.from, first)
	must.NoError(t, err)
	opts := env.options(t, t.TempDir())

	synctest.Test(t, func(t *testing.T) {
		from, err := newDirDestination(&DestinationConfig{Name: "from", Path: first.Dir, Prefix: "/"}, "")
		must.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		answer := make(chan struct{})
		hanging := &source{Destination: from, change: func(name string, rc io.ReadCloser) io.ReadCloser {
			if name != KeyringKey {
				return rc
			}
			return struct {
				io.Reader
				io.Closer
			}{readerFunc(func([]byte) (int, error) {
				cancel()
				<-answer
				return 0, io.EOF
			}), rc}
		}}
		_, err = CopyToDirectory(ctx, hanging, opts)
		must.ErrorIs(t, err, context.Canceled)
		must.ErrorContains(t, err, "; files of this run can still be in "+quoted(opts.Dir)+": "+fileURL(opts.Dir)+" does not answer")
		close(answer)
		synctest.Wait()
	})
}

// The copy is for the user only, also in a place that is open to everybody. Unix refuses such a
// directory: others can put a link in the place of the one of the year.
func TestCopyToDirectory_Private(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	for _, exists := range []bool{false, true} {
		t.Run(map[bool]string{false: "new", true: "empty"}[exists], func(t *testing.T) {
			parent := t.TempDir()
			openToAll(t, parent)
			dir := filepath.Join(parent, "copy")
			opts := env.options(t, dir)
			if exists {
				must.NoError(t, os.Mkdir(dir, 0o700))
				openToAll(t, dir)
				must.False(t, private(t, dir))
			}
			_, err := CopyToDirectory(t.Context(), env.from, opts)
			if exists && runtime.GOOS != "windows" {
				must.ErrorContains(t, err, "others can write to it: run chmod go-w "+quoted(dir)+", or name a new directory")
				must.SliceEmpty(t, files(t, dir))
				return
			}
			must.NoError(t, err)
			checked := 0
			must.NoError(t, filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
				must.NoError(t, err)
				if exists && (p == dir || filepath.Base(p) == LatestKey) {
					return nil // the rights of the directory that was there, which latest.json has too
				}
				checked++
				must.True(t, private(t, p), must.Sprint(p))
				return nil
			}))
			must.Greater(t, 9, checked)
		})
	}
}

// When the store is what fails, the error names it, and not the copy. A file that does not end
// does not fill the disk.
func TestCopyToDirectory_StoreFails(t *testing.T) {
	ci.Parallel(t)
	reset := errors.New("connection reset by peer")
	read := 0
	for name, tc := range map[string]struct {
		change func(rc io.Reader, size int64) io.Reader
		err    string // SIZE is the one of the manifest
	}{
		"breaks off": {func(rc io.Reader, _ int64) io.Reader {
			return io.MultiReader(io.LimitReader(rc, 10), iotest.ErrReader(reset))
		}, reset.Error()},
		"ends early": {func(rc io.Reader, size int64) io.Reader {
			return io.LimitReader(rc, size-1)
		}, "it ends before the SIZE bytes that the manifest says"},
		"does not end": {func(rc io.Reader, _ int64) io.Reader {
			return io.MultiReader(rc, readerFunc(func(p []byte) (int, error) {
				read += len(p)
				return len(p), nil
			}))
		}, "it is larger than the SIZE bytes that the manifest says"},
	} {
		t.Run(name, func(t *testing.T) {
			env := newCopyEnv(t)
			opts := env.options(t, t.TempDir())
			size := env.record.Destinations[0].Objects[structs.BackupObjectKeyring].Size
			env.from.change = func(name string, rc io.ReadCloser) io.ReadCloser {
				if name != KeyringKey {
					return rc
				}
				return struct {
					io.Reader
					io.Closer
				}{tc.change(rc, size), rc}
			}
			_, err := CopyToDirectory(t.Context(), env.from, opts)
			must.EqError(t, err, "failed to read "+env.from.Location(env.record.Path+"/"+KeyringKey)+": "+
				strings.Replace(tc.err, "SIZE", strconv.FormatInt(size, 10), 1))
			must.SliceEmpty(t, files(t, opts.Dir))
		})
	}
	must.Positive(t, read)
	must.Less(t, 1<<20, read)
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// The manifest that was checked is the one in the copy, also when the store changes meanwhile.
func TestCopyToDirectory_ManifestReadOnce(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	opts := env.options(t, t.TempDir())
	checked := make(map[string][]byte)
	for _, name := range []string{ManifestKey, SignatureKey} {
		checked[name] = env.s3.Object(env.bucket, env.folder+name)
	}
	env.from.before = func(name string) error {
		if name == KeyringKey {
			env.changeManifest(t, func(m *Manifest) { m.RaftIndex++ })
			env.damage(t, SignatureKey)
		}
		return nil
	}
	_, err := CopyToDirectory(t.Context(), env.from, opts)
	must.NoError(t, err)
	for name, expected := range checked {
		content, err := os.ReadFile(filepath.Join(opts.Dir, filepath.FromSlash(env.record.Path), name))
		must.NoError(t, err)
		must.True(t, bytes.Equal(expected, content), must.Sprint(name))
	}
}

// What is checked is the copy and not the store: here an object is damaged on its way once.
func TestCopyToDirectory_DamagedOnTheWay(t *testing.T) {
	ci.Parallel(t)
	env := newCopyEnv(t)
	good := env.s3.Object(env.bucket, env.folder+KeyringKey)
	env.damage(t, KeyringKey)
	env.from.before = func(name string) error {
		if name == StateKey && slices.Contains(env.from.got, env.record.Path+"/"+KeyringKey) {
			env.s3.PutObject(env.bucket, env.folder+KeyringKey, good) // the keyring is copied already
		}
		return nil
	}
	_, err := CopyToDirectory(t.Context(), env.from, env.options(t, t.TempDir()))
	must.ErrorContains(t, err, "failed to check the copy: failed to read the keyring of")
	must.True(t, bytes.Equal(good, env.s3.Object(env.bucket, env.folder+KeyringKey)))
}
