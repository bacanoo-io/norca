// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	docker "github.com/fsouza/go-dockerclient"
	"github.com/shoenig/test/must"
)

type tarEntry struct {
	name, body string
	kind       byte // a regular file by default
	link       string
}

func makeTar(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	for _, e := range entries {
		kind := e.kind
		if kind == 0 {
			kind = tar.TypeReg
		}
		must.NoError(t, w.WriteHeader(&tar.Header{Name: e.name, Typeflag: kind, Linkname: e.link, Mode: 0o644, Size: int64(len(e.body))}))
		_, err := io.WriteString(w, e.body)
		must.NoError(t, err)
	}
	must.NoError(t, w.Close())
	return out.Bytes()
}

func readTar(t *testing.T, b []byte) map[string]string {
	t.Helper()
	files := map[string]string{}
	r := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := r.Next()
		if err == io.EOF {
			return files
		}
		must.NoError(t, err)
		body, err := io.ReadAll(r)
		must.NoError(t, err)
		files[h.Name] = string(body)
	}
}

func imageConfig(arch string) (body, id string) {
	body = fmt.Sprintf(`{"os":"linux","architecture":%q}`, arch)
	sum := sha256.Sum256([]byte(body))
	return body, "sha256:" + hex.EncodeToString(sum[:])
}

func TestImageArchive_Choose(t *testing.T) {
	ci.Parallel(t)
	amd, amdID := imageConfig("amd64")
	arm, armID := imageConfig("arm64")
	const digest = "sha256:0000000000000000000000000000000000000000000000000000000000000001"

	cases := []struct {
		name     string
		manifest string // manifest.json
		index    string // index.json
		image    string
		id       string
		err      string
	}{
		{name: "same name", manifest: `[{"Config":"amd","RepoTags":["redis:7"]}]`, image: "redis:7", id: amdID},
		{name: "with the registry in the job", manifest: `[{"Config":"amd","RepoTags":["redis:7"]}]`, image: "docker.io/library/redis:7", id: amdID},
		{name: "with the registry in the archive", manifest: `[{"Config":"amd","RepoTags":["docker.io/library/redis:7"]}]`, image: "redis:7", id: amdID},
		{name: "default tag", manifest: `[{"Config":"amd","RepoTags":["redis:latest"]}]`, image: "redis", id: amdID},
		{name: "no name", manifest: `[{"Config":"./amd","RepoTags":null}]`, image: "redis:7", id: amdID},
		{name: "by ID", manifest: `[{"Config":"amd","RepoTags":["app:1"]},{"Config":"arm"}]`, image: armID, id: armID},
		{name: "by short ID", manifest: `[{"Config":"amd","RepoTags":["app:1"]}]`, image: amdID[7:19], id: amdID},
		{name: "digits as a name", manifest: `[{"Config":"amd","RepoTags":["0123456789ab:latest"]}]`, image: "0123456789ab", id: amdID},
		{name: "by another ID", manifest: `[{"Config":"amd"}]`, image: digest, err: "holds no image"},
		{name: "platforms", manifest: `[{"Config":"arm","RepoTags":["redis:7"]},{"Config":"amd","RepoTags":["redis:7"]}]`, image: "redis:7", id: amdID},
		{name: "platforms in the other order", manifest: `[{"Config":"amd","RepoTags":["redis:7"]},{"Config":"arm","RepoTags":["redis:7"]}]`, image: "redis:7", id: amdID},
		{name: "platforms without a name", manifest: `[{"Config":"amd"},{"Config":"arm"}]`, image: "redis:7", id: amdID},
		{name: "another platform", manifest: `[{"Config":"arm","RepoTags":["redis:7"]}]`, image: "redis:7", id: armID},
		{name: "named beside one without", manifest: `[{"Config":"arm"},{"Config":"amd","RepoTags":["redis:7"]}]`, image: "redis:7", id: amdID},
		{name: "several without a name", manifest: `[{"Config":"amd"},{"Config":"amd2"}]`, image: "redis:7", err: "several images"},
		{name: "another name", manifest: `[{"Config":"amd","RepoTags":["mysql:8"]}]`, image: "redis:7", err: `"mysql:8"`},
		{name: "another tag", manifest: `[{"Config":"amd","RepoTags":["redis:8"]}]`, image: "redis:7", err: `"redis:8"`},
		{name: "another registry", manifest: `[{"Config":"amd","RepoTags":["redis:7"]}]`, image: "reg.example/redis:7", err: `"redis:7"`},
		{name: "one more name", manifest: `[{"Config":"amd","RepoTags":["redis:7","redis:latest"]}]`, image: "redis:7", err: `"redis:latest"`},
		{name: "one more image", manifest: `[{"Config":"amd","RepoTags":["redis:7"]},{"Config":"arm","RepoTags":["mysql:8"]}]`, image: "redis:7", err: `"mysql:8"`},
		{name: "invalid name", manifest: `[{"Config":"amd","RepoTags":["a b"]}]`, image: "redis:7", err: `"a b"`},
		{name: "key in another case", manifest: `[{"Config":"amd","repotags":["mysql:8"]}]`, image: "redis:7", err: `"mysql:8"`},
		{name: "digest of the config", manifest: `[{"Config":"amd","RepoTags":["redis:7"]}]`, image: "redis:7@" + amdID, id: amdID},
		{name: "digest that can't be checked", manifest: `[{"Config":"amd","RepoTags":["redis:7"]}]`, image: "redis:7@" + digest, err: "digest"},
		{name: "digest of the index", index: `{"manifests":[{"digest":"` + digest + `"}]}`, image: "redis@" + digest},
		{name: "digest beside a manifest", manifest: `[{"Config":"amd"}]`, index: `{"manifests":[{"digest":"` + digest + `"}]}`, image: "redis@" + digest, id: amdID},
		{name: "index", index: `{"manifests":[{"digest":"` + digest + `","annotations":{"io.containerd.image.name":"docker.io/library/redis:7","org.opencontainers.image.ref.name":"7"}}]}`, image: "redis:7"},
		{name: "index with a tag only", index: `{"manifests":[{"digest":"` + digest + `","annotations":{"org.opencontainers.image.ref.name":"8"}}]}`, image: "redis:7"},
		{name: "index with another name", index: `{"manifests":[{"annotations":{"io.containerd.image.name":"docker.io/library/mysql:8"}}]}`, image: "redis:7", err: "mysql:8"},
		{name: "index with another reference", index: `{"manifests":[{"annotations":{"org.opencontainers.image.ref.name":"mysql:8"}}]}`, image: "redis:7", err: "mysql:8"},
		{name: "another name in the index only", manifest: `[{"Config":"amd","RepoTags":["redis:7"]}]`, index: `{"manifests":[{"annotations":{"io.containerd.image.name":"mysql:8"}}]}`, image: "redis:7", err: "mysql:8"},
		{name: "neither", image: "redis:7", err: "manifest.json"},
		{name: "config is missing", manifest: `[{"Config":"none","RepoTags":["redis:7"]}]`, image: "redis:7", err: "none"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			entries := []tarEntry{{name: "amd", body: amd}, {name: "amd2", body: amd + " "}, {name: "arm", body: arm}}
			if c.manifest != "" {
				entries = append(entries, tarEntry{name: "manifest.json", body: c.manifest})
			}
			if c.index != "" {
				entries = append(entries, tarEntry{name: "index.json", body: c.index})
			}
			archive, err := readImageArchive(bytes.NewReader(makeTar(t, entries...)))
			id := ""
			if err == nil {
				id, err = archive.choose(c.image, platform{"linux", "amd64"})
			}
			if c.err != "" {
				must.ErrorContains(t, err, c.err)
				return
			}
			must.NoError(t, err)
			must.Eq(t, c.id, id)
		})
	}
}

// What Docker gets has the same images and no name.
func TestImageArchive_WriteUnnamed(t *testing.T) {
	ci.Parallel(t)
	in := makeTar(t,
		tarEntry{name: "layers/", kind: tar.TypeDir},
		tarEntry{name: "layers/1.tar", body: "layer"},
		tarEntry{name: "layers/2.tar", kind: tar.TypeSymlink, link: "1.tar"},
		tarEntry{name: "./manifest.json", body: `[{"Config":"c","RepoTags":["a:1"],"repoTags":["b:1"],"Layers":["layers/1.tar"]}]`},
		tarEntry{name: "index.json", body: `{"schemaVersion":2,"mediaType":"m","manifests":[{"mediaType":"x","digest":"sha256:1","size":3,"platform":{"os":"linux"},"annotations":{"io.containerd.image.name":"a:1"}}]}`},
		tarEntry{name: "repositories", body: `{"a":{"1":"x"}}`},
		tarEntry{name: "blobs/index.json", body: `{"a":"a:1"}`},
	)
	var out bytes.Buffer
	must.NoError(t, writeUnnamed(&out, bytes.NewReader(in)))
	files := readTar(t, out.Bytes())
	must.MapContainsKeys(t, files, []string{"layers", "layers/1.tar", "layers/2.tar", "manifest.json", "index.json", "blobs/index.json"})
	must.MapLen(t, 6, files)
	must.Eq(t, "layer", files["layers/1.tar"])
	must.Eq(t, `{"a":"a:1"}`, files["blobs/index.json"])

	var manifest []map[string]any
	must.NoError(t, json.Unmarshal([]byte(files["manifest.json"]), &manifest))
	must.Eq(t, []map[string]any{{"Config": "c", "RepoTags": nil, "Layers": []any{"layers/1.tar"}}}, manifest)
	var index map[string]any
	must.NoError(t, json.Unmarshal([]byte(files["index.json"]), &index))
	must.Eq(t, map[string]any{"schemaVersion": 2.0, "mediaType": "m", "manifests": []any{
		map[string]any{"mediaType": "x", "digest": "sha256:1", "size": 3.0, "platform": map[string]any{"os": "linux"}},
	}}, index)
}

// Docker follows the links of an archive when it unpacks and reads it, so a name table
// must not come in by one.
func TestImageArchive_Refused(t *testing.T) {
	ci.Parallel(t)
	named := `[{"Config":"c","RepoTags":["a:1"]}]`
	for name, entries := range map[string][]tarEntry{
		"link":           {{name: "x", body: named}, {name: "manifest.json", kind: tar.TypeSymlink, link: "x"}},
		"hard link":      {{name: "x", body: named}, {name: "manifest.json", kind: tar.TypeLink, link: "x"}},
		"below a link":   {{name: "d", kind: tar.TypeSymlink, link: "."}, {name: "d/manifest.json", body: named}},
		"through a link": {{name: "d", kind: tar.TypeSymlink, link: "."}, {name: "e/../d/f", body: named}},
		"device":         {{name: "x", kind: tar.TypeChar}},
		"outside":        {{name: "../manifest.json", body: named}},
		"other case":     {{name: "Manifest.json", body: named}},
		"no JSON":        {{name: "manifest.json", body: "x"}},
		"too large":      {{name: "manifest.json", body: strings.Repeat(" ", maxImageMetadata+1)}},
	} {
		in := makeTar(t, entries...)
		_, err := readImageArchive(bytes.NewReader(in))
		must.Error(t, err, must.Sprint(name))
		must.Error(t, writeUnnamed(io.Discard, bytes.NewReader(in)), must.Sprint(name))
	}
	in := makeTar(t, tarEntry{name: "manifest.json", body: named})
	must.Error(t, writeUnnamed(io.Discard, bytes.NewReader(in[:530])))
}

func loadTask(t *testing.T, image, load string, args ...string) *drivers.TaskConfig {
	cfg := newTaskConfig("", args)
	cfg.Image, cfg.LoadImage = image, load
	task := &drivers.TaskConfig{ID: uuid.Generate(), Name: "web", AllocID: uuid.Generate(), Resources: basicResources}
	must.NoError(t, task.EncodeConcreteDriverConfig(&cfg))
	return task
}

// renameImage writes the archive of busybox with another name, and an image that
// differs by the variable MARK. With gz it is compressed.
func renameImage(t *testing.T, dst, name, mark string, gz bool) {
	src, err := os.ReadFile("test-resources/docker/busybox.tar")
	must.NoError(t, err)
	files := readTar(t, src)
	var manifest []map[string]any
	must.NoError(t, json.Unmarshal([]byte(files["manifest.json"]), &manifest))
	configName := manifest[0]["Config"].(string)
	var config map[string]any
	must.NoError(t, json.Unmarshal([]byte(files[configName]), &config))
	config["config"].(map[string]any)["Env"] = []string{"PATH=/bin", "MARK=" + mark}
	b, err := json.Marshal(config)
	must.NoError(t, err)
	manifest[0]["RepoTags"] = []string{name}
	m, err := json.Marshal(manifest)
	must.NoError(t, err)
	layer := manifest[0]["Layers"].([]any)[0].(string)
	out := makeTar(t, tarEntry{name: configName, body: string(b)}, tarEntry{name: layer, body: files[layer]}, tarEntry{name: "manifest.json", body: string(m)})
	if gz {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		_, err := w.Write(out)
		must.NoError(t, err)
		must.NoError(t, w.Close())
		out = buf.Bytes()
	}
	must.NoError(t, os.WriteFile(dst, out, 0o600))
}

// A loaded image is that of its job: no other job gets it, and no name on the node is
// changed, whatever the archive says.
func TestDockerDriver_LoadImage_OwnJobOnly(t *testing.T) {
	ci.Parallel(t)
	testutil.DockerCompatible(t)
	client := newTestDockerClient(t)
	d := dockerDriverHarness(t, nil)
	name := "registry.invalid/app-" + uuid.Short() + ":1"
	check := []string{"sh", "-c", `test "$MARK" = mine`}

	run := func(task *drivers.TaskConfig, archiveName, mark string, gz bool) error {
		t.Cleanup(d.MkAllocDir(task, true))
		if archiveName != "" {
			renameImage(t, filepath.Join(task.TaskDir().LocalDir, "image.tar"), archiveName, mark, gz)
		}
		if _, _, err := d.StartTask(task); err != nil {
			return err
		}
		defer d.DestroyTask(task.ID, true)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		ch, err := d.WaitTask(ctx, task.ID)
		must.NoError(t, err)
		result := <-ch
		must.NoError(t, result.Err)
		must.Zero(t, result.ExitCode, must.Sprint("the image is another one"))
		return nil
	}

	must.NoError(t, run(loadTask(t, name, "image.tar", check...), name, "mine", false))
	must.NoError(t, run(loadTask(t, name, "image.tar", check...), name, "mine", true))
	_, err := client.InspectImage(name)
	must.ErrorIs(t, err, docker.ErrNoSuchImage)
	// The name is on no registry, so a job without the archive finds nothing.
	must.Error(t, run(loadTask(t, name, "", check...), "", "", false))

	// The name is on the node, as after a pull: the archive changes it neither for a
	// job that names it nor for one that does not.
	src, err := os.Open("test-resources/docker/busybox.tar")
	must.NoError(t, err)
	defer src.Close()
	must.NoError(t, client.LoadImage(docker.LoadImageOptions{InputStream: src}))
	repo, tag, _ := strings.Cut(name, ":")
	must.NoError(t, client.TagImage("busybox:1.29.3", docker.TagImageOptions{Repo: repo, Tag: tag}))
	t.Cleanup(func() { _ = client.RemoveImage(name) })
	before, err := client.InspectImage(name)
	must.NoError(t, err)
	must.NoError(t, run(loadTask(t, name, "image.tar", check...), name, "mine", false))
	images, err := client.ListImages(docker.ListImagesOptions{All: true})
	must.NoError(t, err)
	err = run(loadTask(t, "registry.invalid/other:1", "image.tar", check...), name, "new", false)
	must.ErrorContains(t, err, name)
	imagesAfter, err := client.ListImages(docker.ListImagesOptions{All: true})
	must.NoError(t, err)
	must.Len(t, len(images), imagesAfter)
	after, err := client.InspectImage(name)
	must.NoError(t, err)
	must.Eq(t, before.ID, after.ID)
}
