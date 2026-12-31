// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt/virttest"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"go.uber.org/goleak"
)

const (
	MiB = virt.MiB
	GiB = virt.GiB
)

// TestMain is also the program that ends itself in the middle of its work, see
// TestStore_KilledAtEachStep.
func TestMain(m *testing.M) {
	if order := os.Getenv(childEnv); order != "" {
		runChild(order)
		return
	}
	goleak.VerifyTestMain(m)
}

// diskSpace plays the file systems of the pools.
type diskSpace struct {
	// count lets the files of the pools take their space. It opens directories, and
	// Windows does not delete one that is open. So it is only for tests where nobody
	// deletes at the same time.
	count bool

	mu    sync.Mutex
	fs    map[string]*fakeFS // by the directory of the pool
	other *fakeFS            // for all others
}

type fakeFS struct {
	id    uint64
	total int64
	taken int64 // beside the files of the pools
}

func (d *diskSpace) get(dir string) (fileSystem, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	fake := d.fs[dir]
	if fake == nil {
		fake = d.other
	}
	free := fake.total - fake.taken
	if !d.count {
		return fileSystem{id: fake.id, total: fake.total, free: free}, nil
	}
	_ = filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if info, err := e.Info(); err == nil {
				free -= info.Size()
			}
		}
		return nil
	})
	return fileSystem{id: fake.id, total: fake.total, free: free}, nil
}

func (d *diskSpace) take(bytes int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.other.taken = bytes
}

// files plays what can happen to the file system of a pool.
type files struct {
	mu     sync.Mutex
	hang   map[string]chan struct{} // by the directory of the pool
	mounts map[string]bool
}

// stop lets each look at a pool wait until it goes on again.
func (f *files) stop(dir string) (goOn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	hang := make(chan struct{})
	f.hang[dir] = hang
	return sync.OnceFunc(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.hang, dir)
		close(hang)
	})
}

func (f *files) wait(dir string) {
	f.mu.Lock()
	hang := f.hang[dir]
	f.mu.Unlock()
	if hang != nil {
		<-hang
	}
}

func (f *files) mount(dir string, is bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mounts[dir] = is
}

func (f *files) isMount(dir string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mounts[dir]
}

// bubble runs a test whose time goes on only when all wait. So it can wait for a
// long time, and a slow computer is no slow disk.
func bubble(t *testing.T, test func(t *testing.T, setup *setup)) {
	t.Helper()
	parallel(t)
	synctest.Test(t, func(t *testing.T) {
		w := &web{files: map[string]http.HandlerFunc{}, requests: map[string]int{}}
		w.Server = httptest.NewTestServer(t, w)
		client := newWebClient()
		client.Transport = w.Client().Transport
		w.URL = "https://images.example.com"
		test(t, setupWith(t, w, client))
	})
}

// second adds a pool with a file system of its own, and returns its directory.
func (s *setup) second(t *testing.T, name string) string {
	t.Helper()
	dir := realDir(t, t.TempDir())
	s.pools = append(s.pools, PoolConfig{Name: name, Path: dir, Reserved: "0%", Overcommit: 1})
	s.space.fs[dir] = &fakeFS{id: uint64(len(s.pools)), total: 1024 * GiB}
	return dir
}

// diskFormat is the fake, and it remembers the limits of the conversions. An
// image can also look larger than its file, and need more than it.
type diskFormat struct {
	*virttest.Disks
	virtual int64 // of each image that is not converted yet, 0: the size of its file
	needs   int64 // for the conversion, 0: the size of its file

	once atomic.Bool // the next image that is looked at seems to be damaged

	mu     sync.Mutex
	limits []int64
}

// damaged is the content of a file that is no image any more.
const damaged = "damaged"

func (d *diskFormat) Inspect(ctx context.Context, path, format string) (int64, error) {
	if head, err := os.ReadFile(path); err == nil && string(head) == damaged || d.once.Swap(false) {
		return 0, fmt.Errorf("image %s: %w", path, virt.ErrBadImage)
	}
	size, err := d.Disks.Inspect(ctx, path, format)
	if err == nil && d.virtual > 0 && filepath.Base(path) == "download" {
		return d.virtual, nil
	}
	return size, err
}

func (d *diskFormat) Convert(ctx context.Context, src, format, dst string, maxBytes int64) error {
	d.mu.Lock()
	d.limits = append(d.limits, maxBytes)
	d.mu.Unlock()
	if d.needs > maxBytes {
		return fmt.Errorf("the image needs more than the pool can give: %w", virt.ErrNeedsMore)
	}
	return d.Disks.Convert(ctx, src, format, dst, maxBytes)
}

func (d *diskFormat) given() []int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]int64(nil), d.limits...)
}

// lockedBuffer is a log that a test can read while others write.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// setup is what a test can change before the store is opened.
type setup struct {
	dir    string
	pools  []PoolConfig
	cache  CacheConfig
	format *diskFormat
	space  *diskSpace
	sys    system
	group  int
	log    *lockedBuffer
	web    *web
	state  string // the directory of the agent
	files  *files
}

// hangOnce lets one look at a pool wait: the first one when it is time.
func (s *setup) hangOnce(dir string, isTime func() bool) (goOn func()) {
	hang, mounted := make(chan struct{}), s.sys.mounted
	var once atomic.Bool
	s.sys.mounted = func(of *os.File) (bool, error) {
		if of.Name() == dir && !once.Load() && isTime() && !once.Swap(true) {
			<-hang
		}
		return mounted(of)
	}
	return sync.OnceFunc(func() { close(hang) })
}

func newSetup(t *testing.T) *setup {
	t.Helper()
	w := newWeb(t)
	return setupWith(t, w, w.client())
}

func setupWith(t *testing.T, w *web, client *http.Client) *setup {
	t.Helper()
	dir := realDir(t, t.TempDir())
	space := &diskSpace{other: &fakeFS{id: 1, total: 1024 * GiB}, fs: map[string]*fakeFS{}}
	f := &files{hang: map[string]chan struct{}{}, mounts: map[string]bool{}}
	return &setup{
		dir:    dir,
		state:  t.TempDir(),
		files:  f,
		pools:  []PoolConfig{{Name: "local", Path: dir, Reserved: "0%", Overcommit: 1}},
		cache:  CacheConfig{Pool: "local", MaxSize: "50GiB"},
		format: &diskFormat{Disks: virttest.NewDisks()},
		space:  space,
		sys: system{
			space: func(dir string) (fileSystem, error) {
				f.wait(dir)
				return space.get(dir)
			},
			web: client, patience: time.Minute, answer: 5 * time.Second, hold: 10 * time.Minute,
			owner: func(os.FileInfo) int { return os.Geteuid() },
			mounted: func(dir *os.File) (bool, error) {
				f.wait(dir.Name())
				return f.isMount(dir.Name()), nil
			},
		},
		group: -1,
		log:   &lockedBuffer{},
		web:   w,
	}
}

// realDir is the path as the store sees it. On some systems the directory for
// temporary files is a link.
func realDir(t *testing.T, dir string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(dir)
	must.NoError(t, err)
	return dir
}

func (s *setup) tryOpen() (*Store, error) {
	log := hclog.New(&hclog.LoggerOptions{Level: hclog.Trace, Output: s.log})
	return open(s.pools, s.cache, s.state, s.group, s.format, log, s.sys)
}

func (s *setup) open(t *testing.T) *Store {
	t.Helper()
	store, err := s.tryOpen()
	must.NoError(t, err)
	t.Cleanup(func() { must.NoError(t, store.Close()) })
	return store
}

// web is a server of images. A file can be held up in the middle.
type web struct {
	*httptest.Server

	mu       sync.Mutex
	files    map[string]http.HandlerFunc
	requests map[string]int
}

func newWeb(t *testing.T) *web {
	t.Helper()
	w := &web{files: map[string]http.HandlerFunc{}, requests: map[string]int{}}
	w.Server = httptest.NewUnstartedServer(w)
	w.Config.ErrorLog = hclog.NewNullLogger().StandardLogger(nil)
	w.StartTLS()
	t.Cleanup(w.Close)
	return w
}

func (w *web) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	w.requests[r.URL.Path]++
	serve := w.files[r.URL.Path]
	w.mu.Unlock()
	if serve == nil {
		http.NotFound(rw, r)
		return
	}
	serve(rw, r)
}

func (w *web) client() *http.Client { return clientWith(w.Certificate()) }

func clientWith(cert *x509.Certificate) *http.Client {
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	client := newWebClient()
	client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	return client
}

func (w *web) asked(path string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.requests[path]
}

func (w *web) handle(path string, serve http.HandlerFunc) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.files[path] = serve
}

// file serves data below this path, and returns its source.
func (w *web) file(path string, data []byte) *structs.VMImageSource {
	w.handle(path, func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Length", fmt.Sprint(len(data)))
		_, _ = rw.Write(data)
	})
	return w.source(path, data)
}

// source describes a file that some handler serves.
func (w *web) source(path string, data []byte) *structs.VMImageSource {
	return &structs.VMImageSource{Name: "company" + path, Digest: digestOf(data), URL: w.URL + path, Format: "raw"}
}

// gate serves the first part of data, and the rest when open is closed. gone is
// closed when a client went away before.
func (w *web) gate(path string, data []byte, first int) (src *structs.VMImageSource, open, gone chan struct{}) {
	open, gone = make(chan struct{}), make(chan struct{})
	var once sync.Once
	w.handle(path, func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Length", fmt.Sprint(len(data)))
		_, _ = rw.Write(data[:first])
		rw.(http.Flusher).Flush()
		select {
		case <-open:
			_, _ = rw.Write(data[first:])
		case <-r.Context().Done():
			once.Do(func() { close(gone) })
		}
	})
	return w.source(path, data), open, gone
}

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func fileOf(digest string) string { return strings.TrimPrefix(digest, "sha256:") + ".qcow2" }

// content is an image of this size, another one for each name.
func content(name string, size int64) []byte {
	data := bytes.Repeat([]byte{'.'}, int(size))
	copy(data, name)
	return data
}

// qcow2Image is the start of a qcow2 file that says this size, and then some text.
func qcow2Image(virtual int64, text string) []byte {
	head := make([]byte, 112)
	copy(head, "QFI\xfb")
	binary.BigEndian.PutUint32(head[4:], 3)
	binary.BigEndian.PutUint64(head[24:], uint64(virtual))
	return append(head, text...)
}

func request(owner string, src *structs.VMImageSource, rootSize int64) *ImageRequest {
	return &ImageRequest{
		Owner: owner, Digest: src.Digest, RootSize: rootSize,
		Source: func(context.Context) (*structs.VMImageSource, error) { return src, nil },
	}
}

// cacheImage brings an image into the cache, and nobody holds it then.
func cacheImage(t *testing.T, s *Store, src *structs.VMImageSource) {
	t.Helper()
	must.NoError(t, s.Image(t.Context(), request("loader", src, GiB)))
	s.Release("loader")
}

// markOf is the file that says that the image belonged to another user.
func markOf(s *setup, src *structs.VMImageSource) string {
	return filepath.Join(s.dir, "images", strings.TrimPrefix(src.Digest, digestPrefix)+foreignSuffix)
}

func imagePath(dir string, src *structs.VMImageSource) string {
	return filepath.Join(dir, "images", fileOf(src.Digest))
}

// used says when an image was used for the last time.
func used(t *testing.T, dir string, src *structs.VMImageSource, ago time.Duration) {
	t.Helper()
	at := time.Now().Add(-ago)
	must.NoError(t, os.Chtimes(imagePath(dir, src), at, at))
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	must.NoError(t, err)
	found := []string{}
	for _, e := range entries {
		found = append(found, e.Name())
	}
	return found
}

// nothingLeft says that no call left a file or a number behind.
func nothingLeft(t *testing.T, s *Store) {
	t.Helper()
	// What nobody waits for any more ends by itself.
	eventually(t, "the loads end", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.loads)+len(s.bookings)+len(s.removals)+len(s.making)+len(s.converting)+len(s.leaving) == 0 && s.conversion == nil
	})
	for _, p := range s.pools {
		eventually(t, "tmp is empty", func() bool { return len(names(t, p.dir("tmp"))) == 0 })
	}
}

// evictable returns the images that could leave the cache.
func evictable(t *testing.T, s *Store) []image {
	t.Helper()
	for _, p := range s.pools {
		_ = s.refresh(t.Context(), p)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.view().unused(s.cache)
}

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(time.Minute); !is(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("still waiting: %s", what)
		}
	}
}

// waiting is how many callers wait for a digest.
func (s *Store) waiting(digest string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l := s.loads[strings.TrimPrefix(digest, "sha256:")]; l != nil {
		return len(l.waiters)
	}
	return 0
}

// inBackground returns the error of a call when it comes.
func inBackground(call func() error) <-chan error {
	result := make(chan error, 1)
	go func() { result <- call() }()
	return result
}

func result(t *testing.T, call <-chan error) error {
	t.Helper()
	select {
	case err := <-call:
		return err
	case <-time.After(time.Minute):
		t.Fatal("the call does not return")
		return nil
	}
}

// The program that ends in the middle of its work.

const childEnv = "NORCA_VM_STORE_TEST_CHILD"

type childOrder struct {
	Dir     string
	State   string // the directory of the agent
	StopAt  string // the step at which the program ends
	Source  *structs.VMImageSource
	Cert    []byte
	Owner   string
	HalfOf  string // "Convert" or "Clone": it ends in this call, with a half file
	OnlySee bool   // tries to open the pool, and says if it can
}

const childStopped = 77

// halfFormat ends the program in a call, after a part of the file is written.
type halfFormat struct {
	*virttest.Disks
	in string
}

func (f *halfFormat) Convert(ctx context.Context, src, format, dst string, maxBytes int64) error {
	if f.in == "Convert" {
		_ = os.WriteFile(dst, []byte("fake disk of 5 byt"), 0o600)
		os.Exit(childStopped)
	}
	return f.Disks.Convert(ctx, src, format, dst, maxBytes)
}

func (f *halfFormat) Clone(ctx context.Context, base, dst string, size int64) (bool, error) {
	if f.in == "Clone" {
		_ = os.WriteFile(dst, []byte("fake disk of 5 byt"), 0o600)
		os.Exit(childStopped)
	}
	return f.Disks.Clone(ctx, base, dst, size)
}

func runChild(text string) {
	fail := func(err error) {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	var order childOrder
	fail(json.Unmarshal([]byte(text), &order))
	block, _ := pem.Decode(order.Cert)
	cert, err := x509.ParseCertificate(block.Bytes)
	fail(err)

	space := &diskSpace{other: &fakeFS{id: 1, total: 1024 * GiB}}
	sys := system{
		space: space.get, web: clientWith(cert), patience: time.Minute, answer: time.Minute,
		mounted: func(*os.File) (bool, error) { return false, nil }, owner: func(os.FileInfo) int { return os.Geteuid() },
		step: func(name string) error {
			if name == order.StopAt {
				os.Exit(childStopped)
			}
			return nil
		},
	}
	s, err := open([]PoolConfig{{Name: "local", Path: order.Dir, Reserved: "0%", Overcommit: 1}},
		CacheConfig{Pool: "local", MaxSize: "50GiB"}, order.State, -1,
		&halfFormat{Disks: virttest.NewDisks(), in: order.HalfOf}, hclog.NewNullLogger(), sys)
	fail(err)
	if !order.OnlySee {
		ctx := context.Background()
		fail(s.Image(ctx, request(order.Owner, order.Source, GiB)))
		_, err = s.NewRootDisk(ctx, order.Owner, order.Source.Digest, "local", GiB)
		fail(err)
		fail(s.RemoveRootDisk(order.Owner))
	}
	fail(s.Close())
}

func onWindows() bool { return runtime.GOOS == "windows" }

func parallel(t *testing.T) {
	t.Helper()
	ci.Parallel(t)
}

// withoutLength serves data, and does not say how much it is.
func withoutLength(data []byte) http.HandlerFunc {
	return func(rw http.ResponseWriter, _ *http.Request) {
		rw.(http.Flusher).Flush()
		_, _ = rw.Write(data)
	}
}
