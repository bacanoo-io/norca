// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux && vmhost

package qemu

import (
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

// These tests need the real qemu-img and qemu-io, but no libvirt and no KVM.
// The files are below TMPDIR, so the variable chooses the file system.
//
// hostImageVariable can name a downloaded qcow2 image, for example of cirros.
const hostImageVariable = "NORCA_VM_TEST_IMAGE"

// tool runs a program without any limits and returns its standard output.
func tool(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).Output()
	if exit, ok := err.(*exec.ExitError); ok {
		t.Fatalf("%s %q: %v: %s", name, args, err, exit.Stderr)
	}
	must.NoError(t, err)
	return string(out)
}

func toolFails(name string, args ...string) bool { return exec.Command(name, args...).Run() != nil }

type hostImage struct{ name, path, format string }

// makeHostImages makes images of 300 MiB with 8 MiB of data in them.
func makeHostImages(t *testing.T) []hostImage {
	t.Helper()
	const size = 300 << 20
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }

	random := rand.NewChaCha8([32]byte{1})
	block := make([]byte, 1<<20)
	raw, err := os.Create(path("raw"))
	must.NoError(t, err)
	for i := range int64(8) {
		_, _ = random.Read(block)
		_, err := raw.WriteAt(block, i*37<<20)
		must.NoError(t, err)
	}
	must.NoError(t, raw.Truncate(size))
	must.NoError(t, raw.Close())

	// A file that does not end at a sector.
	must.NoError(t, os.WriteFile(path("odd"), block[:1<<20-100], 0o600))
	tool(t, "qemu-img", "convert", "-f", "raw", "-O", "qcow2", "-c", path("raw"), path("compressed"))
	tool(t, "qemu-img", "convert", "-f", "raw", "-O", "qcow2", "-o", "compat=0.10", path("raw"), path("old"))
	tool(t, "qemu-img", "convert", "-f", "raw", "-O", "qcow2", "-o", "cluster_size=2M", path("raw"), path("clusters"))

	images := []hostImage{
		{"raw", path("raw"), "raw"},
		{"raw, odd size", path("odd"), "raw"},
		{"compressed", path("compressed"), "qcow2"},
		{"version 2", path("old"), "qcow2"},
		{"large clusters", path("clusters"), "qcow2"},
	}
	if cirros := os.Getenv(hostImageVariable); cirros != "" {
		images = append(images, hostImage{"downloaded", cirros, "qcow2"})
	} else {
		t.Logf("%s is not set, so no downloaded image is tested", hostImageVariable)
	}
	return images
}

func TestHostImages_FromImageToDisk(t *testing.T) {
	disks := NewImages("qemu-img")
	for _, image := range makeHostImages(t) {
		t.Run(image.name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			base, dst := filepath.Join(dir, "base"), filepath.Join(dir, "dst")
			var times []string
			step := func(name string, work func()) {
				start := time.Now()
				work()
				times = append(times, fmt.Sprintf("%s %.2fs", name, time.Since(start).Seconds()))
			}
			defer func() { t.Logf("times: %s", strings.Join(times, ", ")) }()

			// plain is what qemu-img makes without the driver. The first read of the
			// image has a line of its own, so the two conversions can be compared.
			plain := filepath.Join(dir, "plain")
			step("read the image", func() { tool(t, "cksum", image.path) })
			step("plain conversion", func() {
				tool(t, "qemu-img", "convert", "-f", image.format, "-O", "qcow2", image.path, plain)
			})
			step("sync of it", func() { tool(t, "sync", plain) })
			good := func(path string) {
				t.Helper()
				step("check", func() {
					must.StrContains(t, tool(t, "qemu-img", "check", "-f", "qcow2", path), "No errors")
				})
				step("compare", func() { tool(t, "qemu-img", "compare", "-f", "qcow2", "-F", "qcow2", plain, path) })
			}

			var size int64
			var err error
			step("Inspect", func() { size, err = disks.Inspect(ctx, image.path, image.format) })
			must.NoError(t, err)
			step("Convert", func() { err = disks.Convert(ctx, image.path, image.format, base) })
			must.NoError(t, err)
			good(base)
			// Once with the image itself, and not each time: that reads and unpacks the
			// whole image again.
			step("compare with the image", func() {
				tool(t, "qemu-img", "compare", "-f", image.format, "-F", "qcow2", image.path, base)
			})
			same, err := disks.Inspect(ctx, base, "qcow2")
			must.NoError(t, err)
			must.Eq(t, size, same)

			_, err = disks.Clone(ctx, base, dst, size-512)
			must.ErrorContains(t, err, "smaller than its image")
			must.FileNotExists(t, dst)

			// Another program says if this file system has reflinks.
			hasReflinks := !toolFails("cp", "--reflink=always", base, filepath.Join(dir, "probe"))
			var shared bool
			step("Clone", func() { shared, err = disks.Clone(ctx, base, dst, 20<<30) })
			must.NoError(t, err)
			must.Eq(t, !hasReflinks, shared)
			t.Logf("size %d, reflinks: %v", size, hasReflinks)
			good(dst)
			must.StrContains(t, tool(t, "qemu-img", "info", "--output=json", "-f", "qcow2", dst), `"virtual-size": 21474836480`)

			// The store gives a disk its own name in another directory.
			moved := filepath.Join(dir, "vms", "one", "root.qcow2")
			must.NoError(t, os.MkdirAll(filepath.Dir(moved), 0o711))
			must.NoError(t, os.Rename(dst, moved))
			good(moved)

			// A second one with the size of its image. What a guest writes is only in
			// its own disk.
			second := filepath.Join(dir, "second")
			_, err = disks.Clone(ctx, base, second, size)
			must.NoError(t, err)
			tool(t, "qemu-io", "-f", "qcow2", "-c", "write -P 171 0 512k", moved)
			tool(t, "qemu-img", "check", "-f", "qcow2", moved)
			must.True(t, toolFails("qemu-img", "compare", "-f", "qcow2", "-F", "qcow2", base, moved))
			good(base)
			good(second)

			// shared is the truth about the base.
			must.NoError(t, os.Rename(base, base+".away"))
			must.Eq(t, shared, toolFails("qemu-io", "-f", "qcow2", "-r", "-c", "read 0 512k", second))
			if !shared {
				good(second)
			}
		})
	}
}

// Images as a real qemu-img makes them. The second look has to find them too,
// so the names in its answer are the right ones.
func TestHostImages_RefusesOtherFiles(t *testing.T) {
	disks := NewImages("qemu-img")
	for _, tc := range []struct {
		name, format, text string // the text of both looks
		make               func(t *testing.T, dir, path string)
	}{
		{"backing file", "qcow2", "backing file", func(t *testing.T, dir, path string) {
			tool(t, "qemu-img", "create", "-q", "-f", "qcow2", "-b", filepath.Join(dir, "other"), "-F", "raw", path)
		}},
		{"data file", "qcow2", "data file", func(t *testing.T, dir, path string) {
			tool(t, "qemu-img", "create", "-q", "-f", "qcow2", "-o", "data_file="+filepath.Join(dir, "data"), path, "1M")
		}},
		{"encryption", "qcow2", "encrypted", func(t *testing.T, _, path string) {
			tool(t, "qemu-img", "create", "-q", "-f", "qcow2", "--object", "secret,id=s,data=password",
				"-o", "encrypt.format=aes,encrypt.key-secret=s", path, "1M")
		}},
		{"encryption with LUKS", "qcow2", "encrypted", func(t *testing.T, _, path string) {
			out, err := exec.Command("qemu-img", "create", "-q", "-f", "qcow2", "--object", "secret,id=s,data=password",
				"-o", "encrypt.format=luks,encrypt.key-secret=s,encrypt.iter-time=10", path, "1M").CombinedOutput()
			// qemu-img measures how fast the processor makes a key, and that does not
			// work on every host.
			if strings.Contains(string(out), "accurate CPU usage") {
				t.Skipf("qemu-img cannot make an image with LUKS here: %s", out)
			}
			must.NoError(t, err, must.Sprint(string(out)))
		}},
		{"other format", "vmdk", "", func(t *testing.T, _, path string) {
			tool(t, "qemu-img", "create", "-q", "-f", "vmdk", path, "1M")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path, dst := filepath.Join(dir, "image"), filepath.Join(dir, "dst")
			must.NoError(t, os.WriteFile(filepath.Join(dir, "other"), make([]byte, 1<<20), 0o600))
			tc.make(t, dir, path)

			_, err := disks.Inspect(t.Context(), path, "qcow2")
			must.ErrorContains(t, err, tc.text)
			must.ErrorContains(t, disks.Convert(t.Context(), path, "qcow2", dst), tc.text)
			must.FileNotExists(t, dst)

			answer := tool(t, "qemu-img", "info", "--output=json", "-f", tc.format, path)
			_, err = checkInfo([]byte(answer), "qcow2")
			must.ErrorContains(t, err, tc.text)
		})
	}
}

// A file that lies about itself is an error of qemu-img, and it ends in time.
func TestHostImages_Damaged(t *testing.T) {
	disks := NewImages("qemu-img")
	for name, change := range map[string]func(h []byte){
		"a table that is too large": func(h []byte) { binary.BigEndian.PutUint32(h[36:], 1<<31) },
		"clusters too large":        func(h []byte) { binary.BigEndian.PutUint32(h[20:], 60) },
		"feature nobody knows":      func(h []byte) { h[72] |= 0x80 },
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "image")
			tool(t, "qemu-img", "create", "-q", "-f", "qcow2", path, "1M")
			data, err := os.ReadFile(path)
			must.NoError(t, err)
			change(data)
			must.NoError(t, os.WriteFile(path, data, 0o600))

			_, err = disks.Inspect(t.Context(), path, "qcow2")
			must.ErrorContains(t, err, "qemu-img info")
			t.Log(err)
		})
	}
}

func TestHostImages_Names(t *testing.T) {
	disks := NewImages("qemu-img")
	for _, name := range []string{"-f", "nbd:127.0.0.1:10809", "json:{}", "two words,size=1", "日本"} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			data := []byte(strings.Repeat("content", 1000))
			must.NoError(t, os.WriteFile(name, data, 0o600))

			must.NoError(t, disks.Convert(t.Context(), name, "raw", name+".base"))
			shared, err := disks.Clone(t.Context(), name+".base", name+".disk", 1<<30)
			must.NoError(t, err)
			dir, err := os.Getwd()
			must.NoError(t, err)
			tool(t, "qemu-img", "compare", "-f", "raw", "-F", "qcow2", dir+"/"+name, dir+"/"+name+".disk")
			t.Logf("needs its base: %v", shared)
		})
	}
}
