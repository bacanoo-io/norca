// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package seed

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func content() *Content {
	return &Content{
		InstanceID: "3f1c7d50-7f2b-4a07-9f0e-9a2d0c3b1e55",
		Hostname:   "ci-runner-0",
		Cards:      []CardConfig{{Name: "main", MAC: "02:00:00:12:34:56", Primary: true}},
		Env:        map[string]string{"RUNNER_POOL": "small", "NORCA_TASK_NAME": "vm"},
		Files: []File{
			{Path: "local/app/run.sh", Mode: 0o755, Data: []byte("#!/bin/sh\n")},
			{Path: "local/app.conf", Mode: 0o644, Data: []byte("a = 1\n")},
			{Path: "local/empty", Mode: 0o644},
			{Path: "local/spool", Mode: fs.ModeDir | 0o755},
			{Path: "secrets/token", Mode: 0o400, Data: []byte("t0ken")},
		},
		UserData: []byte("#cloud-config\npackages: [git]\n"),
	}
}

func write(t *testing.T, c *Content) []byte {
	t.Helper()
	var buf bytes.Buffer
	must.NoError(t, Write(&buf, c))
	return buf.Bytes()
}

// tarOf returns the tar of a seed disk: the names in their order, and the
// headers and the contents by name.
func tarOf(t *testing.T, image []byte) (names []string, headers map[string]*tar.Header, data map[string]string) {
	t.Helper()
	return readTar(t, readISO(t, image).data(t, "norca.tar"))
}

func readTar(t *testing.T, b []byte) (names []string, headers map[string]*tar.Header, data map[string]string) {
	t.Helper()
	headers, data = map[string]*tar.Header{}, map[string]string{}
	for r := tar.NewReader(bytes.NewReader(b)); ; {
		h, err := r.Next()
		if err == io.EOF {
			return names, headers, data
		}
		must.NoError(t, err)
		b, err := io.ReadAll(r)
		must.NoError(t, err)
		must.MapNotContainsKey(t, headers, h.Name)
		names = append(names, h.Name)
		headers[h.Name], data[h.Name] = h, string(b)
	}
}

func TestWrite_SameBytes(t *testing.T) {
	ci.Parallel(t)
	c := content()
	c.Env = map[string]string{}
	for i := range 200 {
		c.Env[fmt.Sprintf("NAME_%d", i)] = fmt.Sprint(i)
	}
	image := write(t, c)
	must.Greater(t, sectorFiles*sectorSize, len(image))
	first := sha256.Sum256(image)

	for range 5 {
		other := *c
		other.Env = map[string]string{}
		maps.Copy(other.Env, c.Env)
		other.Files = slices.Clone(c.Files)
		slices.Reverse(other.Files)
		given := slices.Clone(other.Files)
		must.Eq(t, first, sha256.Sum256(write(t, &other)))
		must.Eq(t, given, other.Files) // the order of the caller stays
	}
}

func TestWrite_ReadBack(t *testing.T) {
	ci.Parallel(t)
	c := content()
	image := readISO(t, write(t, c))
	must.Eq(t, "cidata", image.label)
	must.Eq(t, []string{"meta-data", "network-config", "norca.tar", "user-data", "vendor-data"}, image.names())
	must.Eq(t, string(c.UserData), string(image.data(t, "user-data")))
	must.Eq(t, `{"instance-id":"3f1c7d50-7f2b-4a07-9f0e-9a2d0c3b1e55","local-hostname":"ci-runner-0"}`+"\n", string(image.data(t, "meta-data")))
	must.Eq(t, string(bootScript(GuestDir, "/run")), string(image.data(t, "vendor-data")))

	names, headers, data := readTar(t, image.data(t, "norca.tar"))
	must.Eq(t, []string{
		"env", "local/", "local/app/", "local/app.conf", "local/app/run.sh", "local/empty", "local/spool/", "secrets/", "secrets/token",
	}, names)
	must.Eq(t, "NORCA_TASK_NAME='vm'\nRUNNER_POOL='small'\n", data["env"])
	must.Eq(t, "#!/bin/sh\n", data["local/app/run.sh"])
	must.Eq(t, "a = 1\n", data["local/app.conf"])
	must.Eq(t, "", data["local/empty"])
	must.Eq(t, "t0ken", data["secrets/token"])
	for name, mode := range map[string]int64{
		"env": 0o600, "local/": 0o755, "local/app/": 0o755, "local/app/run.sh": 0o755, "local/app.conf": 0o644,
		"local/spool/": 0o755, "secrets/": 0o700, "secrets/token": 0o400,
	} {
		must.Eq(t, mode, headers[name].Mode, must.Sprint(name))
	}
	for name, h := range headers {
		must.Eq(t, 0, h.Uid, must.Sprint(name))
		must.Eq(t, 0, h.Gid, must.Sprint(name))
		must.Eq(t, "", h.Uname+h.Gname, must.Sprint(name))
		must.Eq(t, "1980-01-01T00:00:00Z", h.ModTime.UTC().Format("2006-01-02T15:04:05Z07:00"), must.Sprint(name))
	}
}

// What a task or an artifact may write everywhere is only for root to write in
// the guest, and nothing runs there with the rights of its owner.
func TestWrite_Modes(t *testing.T) {
	ci.Parallel(t)
	c := content()
	c.Files = []File{
		{Path: "local/a", Mode: 0o777 | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky},
		{Path: "local/d", Mode: 0o777 | fs.ModeDir | fs.ModeSetgid},
	}
	_, headers, _ := tarOf(t, write(t, c))
	must.Eq(t, 0o755, headers["local/a"].Mode)
	must.Eq(t, 0o755, headers["local/d/"].Mode)
}

func TestWrite_Names(t *testing.T) {
	ci.Parallel(t)
	c := content()
	c.Files = nil
	want := []string{
		"local/-rf", "local/a b", "local/it's", `local/"q"`, "local/line\nbreak", `local/back\slash`, "local/$(id)",
		"local/k\xe9", "local/ő", "local/" + strings.Repeat("d/", 200) + "end", "local/" + strings.Repeat("n", 255),
	}
	for _, name := range want {
		c.Files = append(c.Files, File{Path: name, Mode: 0o600, Data: []byte(name)})
	}
	_, headers, data := tarOf(t, write(t, c))
	for _, name := range want {
		must.Eq(t, name, data[name])
		// Some programs know no other way for long names: they skip a PAX
		// header and cut the name.
		must.Eq(t, tar.FormatGNU, headers[name].Format)
	}
}

func TestWrite_Refuses(t *testing.T) {
	ci.Parallel(t)
	const secret = "s3cret"
	file := func(paths ...string) func(*Content) {
		return func(c *Content) {
			for _, p := range paths {
				c.Files = append(c.Files, File{Path: p, Mode: 0o600, Data: []byte(secret)})
			}
		}
	}
	for name, change := range map[string]func(*Content){
		"no instance ID":      func(c *Content) { c.InstanceID = "" },
		"bad user data":       func(c *Content) { c.UserData = []byte("#cloud-config\n- " + secret + "\n") },
		"bad card":            func(c *Content) { c.Cards[0].MAC = secret },
		"empty path":          file(""),
		"other place":         file("env"),
		"only the top":        file("local"),
		"absolute":            file("/local/a"),
		"upwards":             file("local/../../a"),
		"upwards at the end":  file("local/a/.."),
		"dot":                 file("local/./a"),
		"empty part":          file("local//a"),
		"slash at the end":    file("local/b/"),
		"zero byte":           file("local/a\x00b"),
		"too long":            file("local/" + strings.Repeat("a", maxPath)),
		"twice":               file("local/a", "local/a"),
		"file and directory":  file("local/a", "local/a/b"),
		"directory and file":  file("local/a/b", "local/a"),
		"link":                func(c *Content) { c.Files[0].Mode = fs.ModeSymlink | 0o777 },
		"directory with data": func(c *Content) { c.Files[0].Mode = fs.ModeDir | 0o755 },
		"too much":            func(c *Content) { c.Files[0].Data = make([]byte, MaxFiles) },
		"too many": func(c *Content) {
			for i := range maxEntries + 1 {
				c.Files = append(c.Files, File{Path: fmt.Sprintf("local/%d", i)})
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := content()
			change(c)
			var buf bytes.Buffer
			err := Write(&buf, c)
			must.Error(t, err)
			must.StrNotContains(t, err.Error(), secret)
			must.Eq(t, 0, buf.Len()) // no half of a disk
		})
	}
}

// The limit is the one of Collect: user data that was a file of the task counts
// as it did there.
func TestWrite_Limit(t *testing.T) {
	ci.Parallel(t)
	c := content()
	c.UserData = append([]byte("#!/bin/sh\n"), make([]byte, 1<<20)...)
	c.Files = []File{{Path: "local/a", Mode: 0o600, Data: make([]byte, MaxFiles-len(c.UserData))}}
	must.NoError(t, Write(io.Discard, c))
	c.Files[0].Data = make([]byte, MaxFiles-len(c.UserData)+1)
	must.ErrorContains(t, Write(io.Discard, c), "16 MiB")
}

// A guest could not start a program with more, and the disk is in the memory of the host.
func TestCheckEnv(t *testing.T) {
	ci.Parallel(t)
	c := content()
	c.Env = map[string]string{}
	for i := range maxEnv / longestEnv {
		name := fmt.Sprintf("A%d", i)
		c.Env[name] = strings.Repeat("a", longestEnv-len(name)-len("="))
	}
	c.Env["B"] = strings.Repeat("a", maxEnv%longestEnv-len("B="))
	must.NoError(t, CheckEnv(c.Env))
	must.NoError(t, Write(io.Discard, c))

	c.Env["not taken"] = strings.Repeat("a", maxEnv)
	must.NoError(t, CheckEnv(c.Env))
	c.Env["B"] += "a"
	must.ErrorContains(t, CheckEnv(c.Env), "2 MiB")
	must.ErrorContains(t, Write(io.Discard, c), "2 MiB")
}

// Without user data cloud-init gets some that says nothing.
func TestWrite_NoUserData(t *testing.T) {
	ci.Parallel(t)
	c := content()
	c.UserData, c.Env, c.Files = nil, nil, nil
	image := readISO(t, write(t, c))
	must.Eq(t, "#cloud-config\n{}\n", string(image.data(t, "user-data")))
	names, _, _ := readTar(t, image.data(t, "norca.tar"))
	must.Eq(t, []string{"env", "local/", "secrets/"}, names)
}

// failingWriter fails once, at the call number at.
type failingWriter struct{ calls, at int }

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.calls++; w.calls == w.at {
		return 0, io.ErrShortWrite
	}
	return len(p), nil
}

func TestWrite_ErrorOfTheWriter(t *testing.T) {
	ci.Parallel(t)
	var good failingWriter
	must.NoError(t, Write(&good, content()))
	must.Greater(t, 5, good.calls)
	for at := range good.calls {
		must.ErrorIs(t, Write(&failingWriter{at: at + 1}, content()), io.ErrShortWrite)
	}
}

// TestWrite_OtherReader reads the disk with a program that others wrote.
func TestWrite_OtherReader(t *testing.T) {
	ci.Parallel(t)
	c := content()
	path := filepath.Join(t.TempDir(), "seed.iso")
	must.NoError(t, os.WriteFile(path, write(t, c), 0o600))
	want := map[string]string{"user-data": string(c.UserData), "vendor-data": string(bootScript(GuestDir, "/run"))}

	readers := map[string]func(tool, name string) *exec.Cmd{
		"bsdtar":  func(tool, name string) *exec.Cmd { return exec.Command(tool, "-xOf", path, name) },
		"isoinfo": func(tool, name string) *exec.Cmd { return exec.Command(tool, "-R", "-i", path, "-x", "/"+name) },
	}
	found := 0
	for tool, cmd := range readers {
		bin, err := exec.LookPath(tool)
		if err != nil && tool == "bsdtar" {
			bin = filepath.Join(os.Getenv("SystemRoot"), "System32", "tar.exe") // Windows has it under this name
			_, err = os.Stat(bin)
		}
		if err != nil {
			continue
		}
		found++
		for name, content := range want {
			out, err := cmd(bin, name).Output()
			must.NoError(t, err, must.Sprint(tool, name))
			must.Eq(t, content, string(out), must.Sprint(tool, name))
		}
	}
	if found == 0 {
		t.Skip("neither bsdtar nor isoinfo is here")
	}
}
