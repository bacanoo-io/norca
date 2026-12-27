// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"github.com/docker/docker/pkg/archive"
	docker "github.com/fsouza/go-dockerclient"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// The archive of a job says itself which names its images get, and Docker gives a name
// that it knows already to the new image. A job could so replace the image of another
// job. For that reason the archive is read before Docker gets it, one that names
// anything but the image of the job is refused, and Docker gets it without any names:
// the task runs the image by its ID, and nobody finds it by a name.

// The files of an archive that hold names. repositories is what Docker before 1.10
// has written; it is left out.
const (
	manifestFile     = "manifest.json"
	indexFile        = "index.json"
	repositoriesFile = "repositories"
)

// maxImageMetadata is the largest size of a file of the archive that is read into memory.
const maxImageMetadata = 8 << 20

// manifestEntry is an image in manifest.json. Docker reads these fields and no other.
type manifestEntry struct {
	Config       string
	RepoTags     []string
	Layers       []string
	Parent       string          `json:",omitempty"`
	LayerSources json.RawMessage `json:",omitempty"`
}

// imageIndex is index.json, the index of the OCI image layout.
type imageIndex struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType,omitempty"`
	Manifests     []imageDescriptor `json:"manifests"`
}

type imageDescriptor struct {
	MediaType    string            `json:"mediaType"`
	Digest       string            `json:"digest"`
	Size         int64             `json:"size"`
	URLs         []string          `json:"urls,omitempty"`
	Data         []byte            `json:"data,omitempty"`
	Platform     json.RawMessage   `json:"platform,omitempty"`
	ArtifactType string            `json:"artifactType,omitempty"`
	Annotations  map[string]string `json:"annotations,omitempty"`
}

// The annotations of a descriptor that give the image a name.
const (
	annotationImageName = "io.containerd.image.name"
	annotationRefName   = "org.opencontainers.image.ref.name"
)

// imageArchive is what an archive says of its images.
type imageArchive struct {
	images  []archivedImage // from manifest.json
	names   []string        // all names in the archive
	digests []string        // of the images in index.json
}

type archivedImage struct {
	id    string
	names []string
	platform
}

// loadImage loads the archive of the job and returns the ID of its image.
func (d *Driver) loadImage(task *drivers.TaskConfig, driverConfig *TaskConfig, client *docker.Client) (id string, err error) {
	d.logger.Debug("loading image from disk", "archive", filepath.Join(task.TaskDir().LocalDir, driverConfig.LoadImage))

	f, err := openArchive(task, driverConfig.LoadImage)
	if err != nil {
		return "", fmt.Errorf("unable to open image archive: %w", err)
	}
	defer f.Close()

	id, err = loadArchive(client, f, driverConfig.Image)
	if err != nil {
		return "", fmt.Errorf("failed to load image archive %q: %w", driverConfig.LoadImage, err)
	}
	dockerImage, err := client.InspectImage(id)
	if err != nil {
		return "", recoverableErrTimeouts(err)
	}
	d.coordinator.IncrementImageReference(dockerImage.ID, driverConfig.Image, task.ID)
	return dockerImage.ID, nil
}

// openArchive opens the image archive name, relative to the local directory of the
// task. It is a regular file in the directory of the task or in the shared one, and a
// link is followed only inside of it (Norca).
func openArchive(task *drivers.TaskConfig, name string) (*os.File, error) {
	taskDir := task.TaskDir()
	path := filepath.Join(taskDir.LocalDir, name)
	for _, dir := range []string{taskDir.Dir, taskDir.SharedAllocDir} {
		if isParentPath(dir, path) {
			return taskfs.OpenInside(dir, path)
		}
	}
	return nil, fmt.Errorf("%s is neither in the directory of the task nor in the shared one", name)
}

func loadArchive(client *docker.Client, f *os.File, image string) (id string, err error) {
	content, err := decompress(f)
	if err != nil {
		return "", err
	}
	images, err := readImageArchive(content)
	_ = content.Close()
	if err != nil {
		return "", err
	}
	on := daemonPlatform(client)
	id, err = images.choose(image, on)
	if err != nil {
		return "", err
	}
	// The ID is the digest of the content, so an image that is there is this one.
	if id != "" {
		if _, err := client.InspectImage(id); err == nil {
			return id, nil
		}
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	loaded, err := sendArchive(client, f)
	if err != nil {
		return "", err
	}
	return pickLoaded(client, loaded, id, on)
}

// sendArchive loads the archive without its names and returns the IDs of the images,
// as Docker tells them.
func sendArchive(client *docker.Client, f *os.File) ([]string, error) {
	content, err := decompress(f)
	if err != nil {
		return nil, err
	}
	r, w := io.Pipe()
	written := make(chan error, 1)
	go func() {
		err := writeUnnamed(w, content)
		_ = w.CloseWithError(err)
		written <- err
	}()
	var output tailBuffer
	loadErr := client.LoadImage(docker.LoadImageOptions{InputStream: r, OutputStream: &output})
	_ = r.Close()
	err = <-written
	_ = content.Close()
	if err != nil && !errors.Is(err, io.ErrClosedPipe) {
		return nil, err
	}
	if loadErr != nil {
		return nil, recoverableErrTimeouts(loadErr)
	}
	var ids []string
	for _, match := range loadedImageID.FindAllSubmatch(output.b, -1) {
		ids = append(ids, string(match[1]))
	}
	return ids, nil
}

var loadedImageID = regexp.MustCompile(`Loaded image ID: (sha256:[0-9a-f]{64})`)

// tailBuffer keeps the end of what is written.
type tailBuffer struct{ b []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	const limit = 64 << 10
	t.b = append(t.b, p...)
	if len(t.b) > 2*limit {
		t.b = append([]byte(nil), t.b[len(t.b)-limit:]...)
	}
	return len(p), nil
}

// pickLoaded returns the one of the loaded images that the task runs: want, or with the
// containerd store of Docker, which has IDs of its own, the one for its platform.
func pickLoaded(client *docker.Client, loaded []string, want string, on platform) (string, error) {
	if slices.Contains(loaded, want) {
		return want, nil
	}
	var matching []string
	for _, id := range loaded {
		image, err := client.InspectImage(id)
		if err != nil {
			return "", recoverableErrTimeouts(err)
		}
		if (platform{image.OS, image.Architecture}) == on {
			matching = append(matching, id)
		}
	}
	if len(loaded) == 1 {
		matching = loaded
	}
	if len(matching) != 1 {
		return "", fmt.Errorf("%d images were loaded and %d of them are for %s/%s: the one of the task is not known",
			len(loaded), len(matching), on.os, on.arch)
	}
	return matching[0], nil
}

type platform struct{ os, arch string }

// daemonPlatform returns the platform of the images that Docker runs.
func daemonPlatform(client *docker.Client) platform {
	p := platform{runtime.GOOS, runtime.GOARCH}
	if version, err := client.Version(); err == nil {
		if os, arch := version.Get("Os"), version.Get("Arch"); os != "" && arch != "" {
			p = platform{os, arch}
		}
	}
	return p
}

// decompress returns the content of an archive in one of the formats that Docker
// takes. A plain one is returned as the file, which skips over what is not read.
func decompress(f *os.File) (io.ReadCloser, error) {
	magic := make([]byte, 10)
	n, err := io.ReadFull(f, magic)
	if err != nil && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if archive.DetectCompression(magic[:n]) == archive.Uncompressed {
		return struct {
			io.ReadSeeker
			io.Closer
		}{f, io.NopCloser(nil)}, nil
	}
	return archive.DecompressStream(f)
}

// walkArchive calls visit for each entry with its clean name. It refuses what could
// bring in a file with names in another way than as one of these files: Docker unpacks
// the archive and follows the links in it.
func walkArchive(r io.Reader, visit func(h *tar.Header, name string, content io.Reader) error) error {
	links := map[string]bool{}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean(h.Name)
		if h.Typeflag == tar.TypeXGlobalHeader || name == "." {
			continue
		}
		if path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return fmt.Errorf("%q is outside of the archive", h.Name)
		}
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if links[dir] {
				return fmt.Errorf("%q is below a link", h.Name)
			}
		}
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeGNUSparse, tar.TypeDir, tar.TypeLink:
		case tar.TypeSymlink:
			links[name] = true
		default:
			return fmt.Errorf("%q is neither a file nor a directory or a link", h.Name)
		}
		for _, special := range []string{manifestFile, indexFile, repositoriesFile} {
			if strings.EqualFold(name, special) && (name != special || h.Typeflag != tar.TypeReg) {
				return fmt.Errorf("%q is not a regular file with the name %s", h.Name, special)
			}
		}
		if err := visit(h, name, tr); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
}

func readMetadata(h *tar.Header, content io.Reader) ([]byte, error) {
	if h.Size > maxImageMetadata {
		return nil, fmt.Errorf("has %d bytes, more than %d", h.Size, maxImageMetadata)
	}
	b := make([]byte, h.Size)
	_, err := io.ReadFull(content, b)
	return b, err
}

// decodeFirst decodes the first value, as Docker does, and ignores what comes after it.
func decodeFirst(b []byte, v any) error { return json.NewDecoder(bytes.NewReader(b)).Decode(v) }

// readImageArchive reads what the archive says of its images.
func readImageArchive(r io.Reader) (*imageArchive, error) {
	var manifest []manifestEntry
	var index imageIndex
	found := false
	// The configs come before the manifest that names them. A layer is no JSON.
	configs := map[string]archivedImage{}
	err := walkArchive(r, func(h *tar.Header, name string, content io.Reader) error {
		if h.Typeflag != tar.TypeReg || (h.Size > maxImageMetadata && name != manifestFile && name != indexFile) {
			delete(configs, name)
			return nil
		}
		switch name {
		case manifestFile, indexFile:
			found = true
			b, err := readMetadata(h, content)
			if err != nil {
				return err
			}
			if name == manifestFile {
				manifest = nil
				return decodeFirst(b, &manifest)
			}
			index = imageIndex{}
			return decodeFirst(b, &index)
		}
		first := make([]byte, 1)
		if n, _ := io.ReadFull(content, first); n == 0 || first[0] != '{' {
			delete(configs, name)
			return nil
		}
		b, err := io.ReadAll(io.MultiReader(bytes.NewReader(first), content))
		if err != nil {
			return err
		}
		var config struct{ OS, Architecture string }
		_ = json.Unmarshal(b, &config)
		sum := sha256.Sum256(b)
		configs[name] = archivedImage{id: "sha256:" + hex.EncodeToString(sum[:]), platform: platform{config.OS, config.Architecture}}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("neither %s nor %s in it: write it with docker save", manifestFile, indexFile)
	}

	a := &imageArchive{}
	for _, m := range manifest {
		image, ok := configs[path.Clean(m.Config)]
		if !ok {
			return nil, fmt.Errorf("the config %q of an image is missing", m.Config)
		}
		image.names = m.RepoTags
		a.images = append(a.images, image)
		a.names = append(a.names, m.RepoTags...)
	}
	for _, m := range index.Manifests {
		a.digests = append(a.digests, m.Digest)
		if name := m.Annotations[annotationImageName]; name != "" {
			a.names = append(a.names, name)
		} else if ref := m.Annotations[annotationRefName]; strings.ContainsAny(ref, "/:@") {
			// Without one of these it is a tag only
			a.names = append(a.names, ref)
		}
	}
	return a, nil
}

var hexID = regexp.MustCompile(`^(sha256:)?([0-9a-f]{12,64})$`)

// choose returns the ID of the image in the archive that is image of the job, and for the
// platform on when there are several. It is empty for an archive that
// has only the OCI index. An archive with the name of another image is refused; when
// the job names an ID, the names say nothing.
func (a *imageArchive) choose(image string, on platform) (string, error) {
	var candidates []archivedImage
	match := hexID.FindStringSubmatch(image)
	if match != nil {
		for _, img := range a.images {
			if strings.HasPrefix(img.id, "sha256:"+match[2]) {
				candidates = append(candidates, img)
			}
		}
		// Fewer digits can be the name of a repository as well
		if len(match[2]) == 64 && len(candidates) == 0 && !slices.Contains(a.digests, image) {
			return "", fmt.Errorf("it holds no image with the ID %s", image)
		}
	}
	if match == nil || (len(match[2]) < 64 && len(candidates) == 0) {
		candidates = a.images
		want, err := reference.ParseNormalizedNamed(image)
		if err != nil {
			return "", fmt.Errorf("invalid image name %q: %w", image, err)
		}
		digest := ""
		if digested, ok := want.(reference.Digested); ok {
			digest = digested.Digest().String()
		}
		same := func(name string) bool {
			got, err := reference.ParseNormalizedNamed(name)
			if err != nil || got.Name() != want.Name() {
				return false
			}
			tagged, ok := want.(reference.Tagged)
			if !ok && digest != "" {
				return true
			}
			gotTagged, isTagged := reference.TagNameOnly(got).(reference.Tagged)
			wantTag := "latest"
			if ok {
				wantTag = tagged.Tag()
			}
			return !isTagged || gotTagged.Tag() == wantTag
		}
		for _, name := range a.names {
			if !same(name) {
				return "", fmt.Errorf("it holds the image %q, and the image of the task is %q: an archive may hold only this one", name, image)
			}
		}
		if named := slices.DeleteFunc(slices.Clone(a.images), func(i archivedImage) bool { return len(i.names) == 0 }); len(named) > 0 {
			candidates = named
		}
		if digest != "" && !slices.Contains(a.digests, digest) {
			candidates = slices.DeleteFunc(slices.Clone(candidates), func(i archivedImage) bool { return i.id != digest })
			if len(candidates) == 0 {
				return "", fmt.Errorf("it does not show that it holds the image with the digest %s", digest)
			}
		}
	}
	if len(candidates) == 0 {
		return "", nil
	}
	if fit := slices.DeleteFunc(slices.Clone(candidates), func(i archivedImage) bool { return i.platform != on }); len(fit) > 0 {
		candidates = fit
	}
	last := candidates[len(candidates)-1]
	for _, img := range candidates {
		if img.id != last.id && len(img.names) == 0 {
			return "", fmt.Errorf("it holds several images, and none has the name %q", image)
		}
	}
	return last.id, nil
}

// writeUnnamed copies the archive without the names of its images.
func writeUnnamed(w io.Writer, r io.Reader) error {
	tw := tar.NewWriter(w)
	err := walkArchive(r, func(h *tar.Header, name string, content io.Reader) error {
		out := &tar.Header{Typeflag: h.Typeflag, Name: name, Linkname: h.Linkname, Size: h.Size, Mode: h.Mode & 0o777, ModTime: h.ModTime}
		if out.Typeflag == tar.TypeGNUSparse {
			out.Typeflag = tar.TypeReg
		}
		var v any
		switch name {
		case repositoriesFile:
			return nil
		case manifestFile:
			var manifest []manifestEntry
			b, err := readMetadata(h, content)
			if err != nil {
				return err
			}
			if err := decodeFirst(b, &manifest); err != nil {
				return err
			}
			for i := range manifest {
				manifest[i].RepoTags = nil
			}
			v = manifest
		case indexFile:
			var index imageIndex
			b, err := readMetadata(h, content)
			if err != nil {
				return err
			}
			if err := decodeFirst(b, &index); err != nil {
				return err
			}
			for i := range index.Manifests {
				index.Manifests[i].Annotations = nil
			}
			v = index
		}
		if v != nil {
			b, err := json.Marshal(v)
			if err != nil {
				return err
			}
			out.Size = int64(len(b))
			content = bytes.NewReader(b)
		}
		if err := tw.WriteHeader(out); err != nil {
			return err
		}
		if out.Typeflag != tar.TypeReg {
			return nil
		}
		_, err := io.Copy(tw, content)
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}
