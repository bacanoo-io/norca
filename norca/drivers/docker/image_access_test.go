// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/distribution/reference"
	docker "github.com/fsouza/go-dockerclient"
	"github.com/shoenig/test/must"
)

// fakeRegistry is a registry with the repository "private", which one user may read.
type fakeRegistry struct {
	host string
	mu   sync.Mutex
	data map[string][]byte // what it answers for the end of a path
}

const (
	manifestType = "application/vnd.docker.distribution.manifest.v2+json"
	registryUser = "reader"
	registryPass = "secret"
)

func digestOf(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }

func newFakeRegistry(t *testing.T) *fakeRegistry {
	r := &fakeRegistry{data: map[string][]byte{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
		if user, pass, _ := req.BasicAuth(); user != registryUser || pass != registryPass {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"errors":[{"code":"UNAUTHORIZED","message":"authentication required"}]}`)
			return
		}
		if req.URL.Path == "/v2/" {
			return
		}
		r.mu.Lock()
		content, ok := r.data[strings.TrimPrefix(req.URL.Path, "/v2/private/")]
		r.mu.Unlock()
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"errors":[{"code":"MANIFEST_UNKNOWN","message":"manifest unknown"}]}`)
			return
		}
		if strings.Contains(req.URL.Path, "/manifests/") {
			w.Header().Set("Content-Type", manifestType)
			w.Header().Set("Docker-Content-Digest", digestOf(content))
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		if req.Method != http.MethodHead {
			_, _ = w.Write(content)
		}
	}))
	t.Cleanup(srv.Close)
	r.host = strings.TrimPrefix(srv.URL, "http://")
	return r
}

// push gives the tag an image with one file, and returns the ID and the digest of it.
func (r *fakeRegistry) push(t *testing.T, tag, content string) (id string, manifestDigest string) {
	t.Helper()
	var layer, packed bytes.Buffer
	tw := tar.NewWriter(&layer)
	must.NoError(t, tw.WriteHeader(&tar.Header{Name: "file", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))}))
	_, err := io.WriteString(tw, content)
	must.NoError(t, err)
	must.NoError(t, tw.Close())
	zw := gzip.NewWriter(&packed)
	_, err = zw.Write(layer.Bytes())
	must.NoError(t, err)
	must.NoError(t, zw.Close())
	config, err := json.Marshal(map[string]any{
		"os": "linux", "architecture": runtime.GOARCH, "config": map[string]any{},
		"rootfs": map[string]any{"type": "layers", "diff_ids": []string{digestOf(layer.Bytes())}},
	})
	must.NoError(t, err)
	blob := func(mediaType string, b []byte) map[string]any {
		r.data["blobs/"+digestOf(b)] = b
		return map[string]any{"mediaType": mediaType, "digest": digestOf(b), "size": len(b)}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	manifest, err := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": manifestType,
		"config": blob("application/vnd.docker.container.image.v1+json", config),
		"layers": []any{blob("application/vnd.docker.image.rootfs.diff.tar.gzip", packed.Bytes())},
	})
	must.NoError(t, err)
	manifestDigest = digestOf(manifest)
	r.data["manifests/"+tag], r.data["manifests/"+manifestDigest] = manifest, manifest
	return digestOf(config), manifestDigest
}

// TestDriver_VerifyImageAccess asks a registry for the image of a task, with images of it
// on the node already.
func TestDriver_VerifyImageAccess(t *testing.T) {
	ci.Parallel(t)
	if runtime.GOOS == "windows" {
		t.Skip("the image is one for Linux")
	}
	client := newTestDockerClient(t)
	registry := newFakeRegistry(t)
	image := registry.host + "/private:1"
	oldID, oldDigest := registry.push(t, "1", "old "+registry.host)

	good := DockerAuth{Username: registryUser, Password: registryPass}
	create := func(verify bool, cfg TaskConfig) (string, error) {
		task, _, _ := dockerTask(t)
		d := dockerDriverHarness(t, map[string]any{"verify_image_access": verify, "gc": map[string]any{"image": false}})
		t.Cleanup(d.MkAllocDir(task, true))
		copyImage(t, task.TaskDir(), "busybox.tar")
		cfg.ImagePullTimeout = "1m"
		return d.Impl().(*Driver).createImage(task, &cfg, client)
	}
	t.Cleanup(func() {
		cleanSlate(client, oldID)
		_ = client.RemoveImage(image) // only the name, it is that of busybox at the end
	})

	refused := func(image string, auth DockerAuth, want string) {
		t.Helper()
		_, err := create(true, TaskConfig{Image: image, Auth: auth})
		must.ErrorContains(t, err, "verify_image_access")
		must.ErrorContains(t, err, want)
		must.False(t, structs.IsRecoverable(err))
	}

	// Not on the node
	refused(image, DockerAuth{}, image)
	id, err := create(true, TaskConfig{Image: image, Auth: good})
	must.NoError(t, err)
	must.Eq(t, oldID, id)

	// On the node, also with its name
	must.NoError(t, client.TagImage(oldID, docker.TagImageOptions{Repo: registry.host + "/private", Tag: "1"}))
	id, err = create(false, TaskConfig{Image: image})
	must.NoError(t, err)
	must.Eq(t, oldID, id)
	refused(image, DockerAuth{}, image)
	refused(image, DockerAuth{Username: registryUser, Password: "wrong"}, image)
	refused(registry.host+"/private@"+oldDigest, DockerAuth{}, oldDigest)
	for _, name := range []string{image, "https://" + image, registry.host + "/private@" + oldDigest, image + "@" + oldDigest} {
		id, err = create(true, TaskConfig{Image: strings.TrimPrefix(name, "https://"), Auth: good})
		must.NoError(t, err, must.Sprint(name))
		must.Eq(t, oldID, id)
	}

	// Without a name nobody can be asked, also with credentials
	for _, id := range []string{oldID, strings.TrimPrefix(oldID, "sha256:"), oldID[:len("sha256:")+12]} {
		refused(id, good, "by its ID")
	}
	refused(registry.host+"/private:none", good, "manifest unknown")
	refused("Not/A:name:", good, "invalid")

	// The image that the registry has now is the one that runs, whatever has its name
	loadBusybox(t, client)
	must.NoError(t, client.TagImage(busyboxLoadedID, docker.TagImageOptions{Repo: registry.host + "/private", Tag: "1", Force: true}))
	id, err = create(true, TaskConfig{Image: image, Auth: good})
	must.NoError(t, err)
	must.Eq(t, oldID, id)
	newID, _ := registry.push(t, "1", "new "+registry.host)
	t.Cleanup(func() { cleanSlate(client, newID) })
	id, err = create(true, TaskConfig{Image: image, Auth: good})
	must.NoError(t, err)
	must.Eq(t, newID, id)

	// An archive of the task is its own image, but it is not one for an image of the node
	id, err = create(true, TaskConfig{Image: "busybox:1.29.3", LoadImage: "busybox.tar"})
	must.NoError(t, err)
	must.Eq(t, busyboxLoadedID, id)
	id, err = create(true, TaskConfig{Image: busyboxLoadedID, LoadImage: "busybox.tar"})
	must.NoError(t, err)
	must.Eq(t, busyboxLoadedID, id)
	_, err = create(true, TaskConfig{Image: oldID, LoadImage: "busybox.tar"})
	must.ErrorContains(t, err, "holds no image")
}

// TestAskRegistry checks what an answer of the Docker daemon means for the task.
func TestAskRegistry(t *testing.T) {
	ci.Parallel(t)
	const sum = "sha256:59788edf1f3e78cd0ebe6ce1446e9d10788225db3dedcfd1a59f764bad2b2690"
	named, err := reference.ParseNormalizedNamed("r.test/a:1")
	must.NoError(t, err)
	auth := &docker.AuthConfiguration{Username: "u", Password: "p?>~", IdentityToken: "t"}
	for _, c := range []struct {
		name    string
		status  int
		message string
		want    string // the error, empty when there is none
		again   bool
	}{
		{name: "access", status: 200, message: `{"Descriptor":{"digest":"` + sum + `"}}`},
		{name: "no digest", status: 200, message: `{}`, want: "digest", again: true},
		{name: "not a digest", status: 200, message: `{"Descriptor":{"digest":"sha256:../x"}}`, want: "digest", again: true},
		{name: "unauthorized", status: 401, message: `{"message":"unauthorized: authentication required"}`, want: "authentication required"},
		{name: "denied", status: 403, message: `{"message":"denied: requested access to the resource is denied"}`, want: "denied"},
		{name: "unknown", status: 404, message: `{"message":"manifest unknown: manifest unknown"}`, want: "manifest unknown"},
		{name: "wrong password", status: 500, message: `{"message":"Head \"https://r/v2/a/manifests/1\": unauthorized: incorrect username or password"}`, want: "incorrect username"},
		{name: "no credentials", status: 500, message: `{"message":"Get \"http://r/v2/a/manifests/1\": no basic auth credentials"}`, want: "no basic auth"},
		{name: "too many requests", status: 429, message: `{"message":"toomanyrequests: rate limit"}`, want: "toomanyrequests", again: true},
		{name: "registry away", status: 500, message: `{"message":"Get \"https://r/v2/denied/\": dial tcp: lookup r: no such host"}`, want: "no such host", again: true},
		{name: "registry broken", status: 503, message: `{"message":"unavailable: try later"}`, want: "try later", again: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var header string
			daemon := newFakeDaemon(t, func(w http.ResponseWriter, r *http.Request, call string) {
				header = r.Header.Get("X-Registry-Auth")
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.message)
			})
			got, err := askRegistry(daemon.client, named, auth, time.Minute)
			must.Eq(t, 1, daemon.count("GET /distribution/r.test/a:1/json"))
			must.Eq(t, "eyJ1c2VybmFtZSI6InUiLCJwYXNzd29yZCI6InA_XHUwMDNlfiIsImlkZW50aXR5dG9rZW4iOiJ0In0=", header)
			if c.want == "" {
				must.NoError(t, err)
				must.Eq(t, "r.test/a@"+sum, got)
				return
			}
			must.ErrorContains(t, err, c.want)
			must.ErrorContains(t, err, "r.test/a:1")
			must.Eq(t, c.again, structs.IsRecoverable(err))
		})
	}

	t.Run("slow", func(t *testing.T) {
		done := make(chan struct{})
		daemon := newFakeDaemon(t, func(w http.ResponseWriter, r *http.Request, call string) { <-done })
		defer close(done)
		start := time.Now()
		_, err := askRegistry(daemon.client, named, nil, 100*time.Millisecond)
		must.Error(t, err)
		must.True(t, structs.IsRecoverable(err))
		must.Less(t, 10*time.Second, time.Since(start))
		// The client of the driver keeps its own time limit
		must.Zero(t, daemon.client.HTTPClient.Timeout)
	})
}

// TestDriver_StartTask_VerifyImageAccess checks the errors of a start.
func TestDriver_StartTask_VerifyImageAccess(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)
	if runtime.GOOS == "windows" {
		t.Skip("the image is one for Linux")
	}
	registry := newFakeRegistry(t)
	registry.push(t, "1", registry.host)
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	must.NoError(t, err)
	must.NoError(t, closed.Close())

	start := func(image string) error {
		d := dockerDriverHarness(t, map[string]any{"verify_image_access": true})
		task, cfg, _ := dockerTask(t)
		cfg.Image, cfg.LoadImage, cfg.ImagePullTimeout = image, "", "1m"
		must.NoError(t, task.EncodeConcreteDriverConfig(cfg))
		defer d.MkAllocDir(task, true)()
		_, _, err := d.StartTask(task)
		return err
	}

	err = start(registry.host + "/private:1")
	must.ErrorContains(t, err, "verify_image_access")
	must.False(t, structs.IsRecoverable(err))

	err = start(closed.Addr().String() + "/private:1")
	must.ErrorContains(t, err, "could not be asked")
	must.True(t, structs.IsRecoverable(err))
}
