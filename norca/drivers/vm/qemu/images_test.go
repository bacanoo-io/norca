// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package qemu

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"golang.org/x/sys/unix"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// No test here runs in parallel with others: a script that was just written
// cannot be started while another test starts a process that still has it open.

// fakeTool is a shell program in place of qemu-img. It says things to the test
// through a pipe with a name, because it may not write files.
type fakeTool struct {
	*Images
	dir  string // for the files of the test
	pipe int
	got  []byte
}

// The parts of the shell programs. say hands a line to the test, and args are
// the arguments of the program, each one in brackets. The program takes its own
// directory from its name, because a path in the text of a script would be read
// by the shell.
const (
	fakeHead = `#!/bin/sh
own=${0%/*}
say() { printf '%s\n' "$*" > "$own/pipe"; }
args() { say "$(printf '<%s> ' "$@")"; }
info() { cat "$own/info"; }
for last; do :; done
`
	// fakeWork does what the callers need from qemu-img.
	fakeWork = `args "$@"
case "$1" in
info) info ;;
convert) echo converted > "$last" ;;
esac`
)

// newFakeTool makes a program that calls every image good (goodInfo).
func newFakeTool(t *testing.T, body string) *fakeTool {
	t.Helper()
	own := t.TempDir()
	program, pipe := filepath.Join(own, "qemu-img"), filepath.Join(own, "pipe")
	must.NoError(t, os.WriteFile(filepath.Join(own, "info"), []byte(goodInfo), 0o644))
	must.NoError(t, os.WriteFile(program, []byte(fakeHead+body+"\n"), 0o755))
	must.NoError(t, unix.Mkfifo(pipe, 0o600))
	fd, err := unix.Open(pipe, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	must.NoError(t, err)
	t.Cleanup(func() { _ = unix.Close(fd) })
	return &fakeTool{Images: NewImages(program), dir: t.TempDir(), pipe: fd}
}

func (f *fakeTool) says(t *testing.T, info string) {
	t.Helper()
	must.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(f.program), "info"), []byte(info), 0o644))
}

// said returns the lines that the program said since the last call.
func (f *fakeTool) said(t *testing.T) []string {
	t.Helper()
	for {
		buf := make([]byte, 64<<10)
		n, err := unix.Read(f.pipe, buf)
		if errors.Is(err, unix.EAGAIN) {
			break
		}
		if !errors.Is(err, unix.EINTR) {
			must.NoError(t, err)
			f.got = append(f.got, buf[:n]...)
		}
	}
	end := bytes.LastIndexByte(f.got, '\n') + 1
	lines := strings.Split(string(f.got[:end]), "\n")
	f.got = f.got[end:]
	return lines[:len(lines)-1]
}

// waitSaid waits for the next lines of a program that runs.
func (f *fakeTool) waitSaid(t *testing.T) (lines []string) {
	t.Helper()
	waitUntil(t, "the program says something", func() bool {
		lines = f.said(t)
		return len(lines) > 0
	})
	return lines
}

func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(done), wait.Timeout(time.Minute), wait.Gap(5*time.Millisecond)),
		must.Sprint("waiting until ", what))
}

// file makes a file with this start in the directory of the test.
func (f *fakeTool) file(t *testing.T, name string, head []byte) string {
	t.Helper()
	path := filepath.Join(f.dir, name)
	must.NoError(t, os.WriteFile(path, head, 0o600))
	return path
}

// processRuns says if a process is there and is more than an entry that nobody
// has collected yet.
func processRuns(t *testing.T, pid string) bool {
	t.Helper()
	_, err := strconv.Atoi(pid)
	must.NoError(t, err)
	stat, err := os.ReadFile("/proc/" + pid + "/stat")
	if err != nil {
		must.True(t, errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ESRCH))
		return false
	}
	fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
	return fields[0] != "Z" && fields[0] != "X"
}

func TestInspect(t *testing.T) {
	f := newFakeTool(t, fakeWork)
	must.Eq(t, "qcow2", f.Name())

	image := f.file(t, "image", qcow2Head(3, nil))
	size, err := f.Inspect(t.Context(), image, "qcow2")
	must.NoError(t, err)
	must.Eq(t, 117440512, size)
	must.Eq(t, []string{"<info> <--output=json> <-f> <qcow2> <" + image + "> "}, f.said(t))
}

// Other files are found by the header, before qemu-img starts, and once more by
// what qemu-img says.
func TestInspect_RefusesOtherFiles(t *testing.T) {
	good := qcow2Head(3, nil)
	for _, tc := range []struct {
		name, format string
		head         []byte
		info         string
		err          string
		calls        int // of info
	}{
		{"backing file in the header", "qcow2", qcow2Head(3, withBackingFile), goodInfo, "backing file", 0},
		{"data file in the header", "qcow2", qcow2Head(3, withDataFile), goodInfo, "data file", 0},
		{"encryption in the header", "qcow2", qcow2Head(3, withEncryption), goodInfo, "encrypted", 0},
		{"not the named format", "qcow2", []byte("KDMV"), goodInfo, "not a qcow2 image", 0},
		{"format that is not supported", "vmdk", []byte("KDMV"), goodInfo, "not supported", 0},
		{"backing file", "qcow2", good, infoWith(`"backing-filename": "/etc/shadow"`), "backing file", 1},
		{"data file", "qcow2", good, strings.Replace(goodInfo, `"compat"`, `"data-file": "/etc/shadow", "compat"`, 1), "data file", 1},
		{"encryption", "qcow2", good, infoWith(`"encrypted": true`), "encrypted", 1},
		{"other format", "qcow2", good, strings.Replace(goodInfo, `"qcow2"`, `"vmdk"`, 1), `format "vmdk"`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeTool(t, fakeWork)
			f.says(t, tc.info)
			image, dst := f.file(t, "image", tc.head), filepath.Join(f.dir, "dst")

			_, err := f.Inspect(t.Context(), image, tc.format)
			must.ErrorContains(t, err, tc.err)
			must.ErrorContains(t, err, image)
			must.ErrorIs(t, err, virt.ErrBadImage)
			must.Len(t, tc.calls, f.said(t))

			// Convert does not trust its caller to have asked before.
			must.ErrorContains(t, f.Convert(t.Context(), image, tc.format, dst, 1<<30), tc.err)
			calls := f.said(t)
			must.Len(t, tc.calls, calls)
			must.StrNotContains(t, strings.Join(calls, ""), "<convert>")
			must.FileNotExists(t, dst)
		})
	}
}

// Only a file is read: a pipe would wait for ever, and a link leads elsewhere.
func TestInspect_OnlyFiles(t *testing.T) {
	f := newFakeTool(t, fakeWork)
	image := f.file(t, "image", nil)
	link, pipe := filepath.Join(f.dir, "link"), filepath.Join(f.dir, "a-pipe")
	must.NoError(t, os.Symlink(image, link))
	must.NoError(t, unix.Mkfifo(pipe, 0o600))

	for _, path := range []string{link, pipe, f.dir, "/dev/null", ""} {
		_, err := f.Inspect(t.Context(), path, "raw")
		must.Error(t, err, must.Sprint(path))
	}
	_, err := f.Inspect(t.Context(), filepath.Join(f.dir, "none"), "raw")
	must.ErrorIs(t, err, fs.ErrNotExist)
	must.SliceEmpty(t, f.said(t))
}

func TestConvert(t *testing.T) {
	f := newFakeTool(t, fakeWork)
	image, dst := f.file(t, "image", qcow2Head(3, nil)), filepath.Join(f.dir, "dst")

	must.NoError(t, f.Convert(t.Context(), image, "qcow2", dst, 1<<30))
	must.Eq(t, []string{
		"<info> <--output=json> <-f> <qcow2> <" + image + "> ",
		"<convert> <-q> <-f> <qcow2> <-O> <qcow2> <" + image + "> <" + dst + "> ",
	}, f.said(t))
	content, err := os.ReadFile(dst)
	must.NoError(t, err)
	must.Eq(t, "converted\n", string(content))

	// A disk has the secrets of a guest. No other user of the host reads it.
	info, err := os.Stat(dst)
	must.NoError(t, err)
	must.Eq(t, 0o600, info.Mode())

	// A file that is there already is never written over.
	before := f.file(t, "before", []byte("precious"))
	must.ErrorIs(t, f.Convert(t.Context(), image, "qcow2", before, 1<<30), fs.ErrExist)
	must.ErrorIs(t, f.Convert(t.Context(), image, "qcow2", image, 1<<30), fs.ErrExist)
	content, err = os.ReadFile(before)
	must.NoError(t, err)
	must.Eq(t, "precious", string(content))
	must.StrNotContains(t, strings.Join(f.said(t), ""), "<convert>")
}

func TestConvert_Fails(t *testing.T) {
	f := newFakeTool(t, `[ "$1" = info ] && info && exit; echo "qemu-img: error while writing:
	No space left on device" >&2; exit 1`)
	image, dst := f.file(t, "image", qcow2Head(3, nil)), filepath.Join(f.dir, "dst")

	err := f.Convert(t.Context(), image, "qcow2", dst, 1<<30)
	must.ErrorContains(t, err, "qemu-img convert")
	must.ErrorContains(t, err, "error while writing: No space left on device")
	must.ErrorContains(t, err, "exit status 1")
	must.ErrorIs(t, err, unix.ENOSPC) // so that another host is tried
	must.FileNotExists(t, dst)
}

// A small image can become a very large disk, so the caller says how much there
// is for it. The image in this test claims 112 MiB.
func TestConvert_MaxBytes(t *testing.T) {
	const fits = 1 << 20 // the limit is a whole number of sectors
	for name, writes := range map[string]string{
		"up to the limit": `exec head -c 1048576 /dev/zero > "$last"`,
		// The kernel ends the program with a signal ...
		"signal": `exec head -c 1048577 /dev/zero > "$last"`,
		// ... or refuses the write, if a thread writes that takes no signals. This is
		// what the real qemu-img says then.
		"text": `echo part > "$last"; echo "qemu-img: error while writing at byte 1048576: File too large" >&2; exit 1`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeTool(t, `[ "$1" = info ] && info && exit; `+writes)
			image, dst := f.file(t, "image", qcow2Head(3, nil)), filepath.Join(f.dir, "dst")

			err := f.Convert(t.Context(), image, "qcow2", dst, fits)
			if name == "up to the limit" {
				must.NoError(t, err)
				return
			}
			must.ErrorIs(t, err, virt.ErrNeedsMore)
			must.ErrorContains(t, err, "needs more than the pool can give")
			must.ErrorContains(t, err, "112 MiB")
			must.ErrorContains(t, err, "1.0 MiB")
			must.FileNotExists(t, dst)
		})
	}

	t.Run("no limit", func(t *testing.T) {
		f := newFakeTool(t, fakeWork)
		image, dst := f.file(t, "image", qcow2Head(3, nil)), filepath.Join(f.dir, "dst")
		for _, none := range []int64{0, -1} {
			must.ErrorContains(t, f.Convert(t.Context(), image, "qcow2", dst, none), "has to be above 0")
		}
		must.SliceEmpty(t, f.said(t))
		must.FileNotExists(t, dst)
	})
}

// Convert and Clone return only when the content is on the disk, but a caller
// that leaves does not wait for that: nothing can stop the kernel in it.
func TestImages_Sync(t *testing.T) {
	for name, call := range map[string]func(f *fakeTool, ctx context.Context, image, dst string) error{
		"Convert": func(f *fakeTool, ctx context.Context, image, dst string) error {
			return f.Convert(ctx, image, "qcow2", dst, 1<<30)
		},
		"Clone": func(f *fakeTool, ctx context.Context, image, dst string) error {
			_, err := f.Clone(ctx, image, dst, 20<<30)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeTool(t, fakeWork)
			image, dst := f.file(t, "image", qcow2Head(3, nil)), filepath.Join(f.dir, "dst")

			synced := ""
			f.sync = func(file *os.File) error { synced = file.Name(); return nil }
			must.NoError(t, call(f, t.Context(), image, dst))
			must.Eq(t, dst, synced)
			must.NoError(t, os.Remove(dst))

			f.sync = func(*os.File) error { return unix.EIO }
			must.ErrorIs(t, call(f, t.Context(), image, dst), unix.EIO)
			must.FileNotExists(t, dst)

			ctx, cancel := context.WithCancel(t.Context())
			release, ended := make(chan struct{}), make(chan struct{})
			f.sync = func(*os.File) error {
				defer close(ended)
				cancel()
				<-release
				return nil
			}
			must.ErrorIs(t, call(f, ctx, image, dst), context.Canceled)
			must.FileNotExists(t, dst)
			close(release)
			<-ended
		})
	}
}

func TestClone_ReflinkOrLayer(t *testing.T) {
	const (
		least = 117440512 // the size in goodInfo
		large = 20 << 30
	)
	copies := func(dst, src *os.File) error { _, err := io.Copy(dst, src); return err }
	fails := func(err error) func(dst, src *os.File) error {
		return func(*os.File, *os.File) error { return &os.SyscallError{Syscall: "ioctl", Err: err} }
	}

	for _, tc := range []struct {
		name    string
		reflink func(dst, src *os.File) error
		size    int64
		shared  bool
		call    string // after info, BASE and DST stand for the files
		err     string
	}{
		{"reflink", copies, large, false, "<resize> <-q> <-f> <qcow2> <DST> <21474836480> ", ""},
		{"reflink, same size", copies, least, false, "", ""},
		{"reflink, one byte more", copies, least + 1, false, "<resize> <-q> <-f> <qcow2> <DST> <117441024> ", ""},

		{"layer", fails(unix.EOPNOTSUPP), large, true, "<create> <-q> <-f> <qcow2> <-b> <BASE> <-F> <qcow2> <DST> <21474836480> ", ""},
		{"layer, same size", fails(unix.EOPNOTSUPP), least, true, "<create> <-q> <-f> <qcow2> <-b> <BASE> <-F> <qcow2> <DST> <117440512> ", ""},
		{"layer, another file system", fails(unix.EXDEV), least, true, "<create> <-q> <-f> <qcow2> <-b> <BASE> <-F> <qcow2> <DST> <117440512> ", ""},
		{"layer, call not known", fails(unix.ENOTTY), least, true, "<create> <-q> <-f> <qcow2> <-b> <BASE> <-F> <qcow2> <DST> <117440512> ", ""},
		{"layer, call refused", fails(unix.EINVAL), least, true, "<create> <-q> <-f> <qcow2> <-b> <BASE> <-F> <qcow2> <DST> <117440512> ", ""},

		// A layer would hide these, or fail with a worse text.
		{"no space", fails(unix.ENOSPC), large, false, "", "no space left"},
		{"broken disk", fails(unix.EIO), large, false, "", "input/output error"},
		{"smaller than its image", copies, least - 512, false, "", "smaller than its image"},
		{"size below zero", copies, -1, false, "", "smaller than its image"},
		{"size too large to count", copies, 1<<63 - 1, false, "", "smaller than its image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeTool(t, fakeWork)
			f.reflink = tc.reflink
			base, dst := f.file(t, "base", qcow2Head(3, nil)), filepath.Join(f.dir, "dst")

			shared, err := f.Clone(t.Context(), base, dst, tc.size)
			must.Eq(t, tc.shared, shared)
			calls := f.said(t)
			must.StrHasPrefix(t, "<info> ", calls[0])
			call := strings.NewReplacer("BASE", base, "DST", dst).Replace(tc.call)
			must.Eq(t, call, strings.Join(calls[1:], "\n"))
			if tc.err != "" {
				must.ErrorContains(t, err, tc.err)
				must.FileNotExists(t, dst)
				return
			}
			must.NoError(t, err)
			info, err := os.Stat(dst)
			must.NoError(t, err)
			must.Eq(t, 0o600, info.Mode())
		})
	}
}

func TestClone_Refuses(t *testing.T) {
	f := newFakeTool(t, fakeWork)
	base := f.file(t, "base", qcow2Head(3, nil))

	// Nothing is written over, whatever way it takes.
	_, err := f.Clone(t.Context(), base, base, 20<<30)
	must.ErrorIs(t, err, fs.ErrExist)

	// A base that needs a file itself was not made by Convert.
	layer, dst := f.file(t, "layer", qcow2Head(3, withBackingFile)), filepath.Join(f.dir, "dst")
	_, err = f.Clone(t.Context(), layer, dst, 20<<30)
	must.ErrorContains(t, err, "backing file")
	must.FileNotExists(t, dst)
}

func TestClone_ToolFails(t *testing.T) {
	for name, noReflink := range map[string]bool{"resize": false, "create": true} {
		t.Run(name, func(t *testing.T) {
			f := newFakeTool(t, `[ "$1" = info ] && info && exit; echo "$1 is broken" >&2; exit 1`)
			f.reflink = func(*os.File, *os.File) error {
				if noReflink {
					return unix.EOPNOTSUPP
				}
				return nil
			}
			dst := filepath.Join(f.dir, "dst")
			_, err := f.Clone(t.Context(), f.file(t, "base", qcow2Head(3, nil)), dst, 20<<30)
			must.ErrorContains(t, err, name+" is broken")
			must.FileNotExists(t, dst)
		})
	}
}

// Whatever the file system of this test can do, the answer has to fit it.
func TestClone_ThisFileSystem(t *testing.T) {
	f := newFakeTool(t, fakeWork)
	head := qcow2Head(3, nil)
	base, dst := f.file(t, "base", head), filepath.Join(f.dir, "dst")

	shared, err := f.Clone(t.Context(), base, dst, 20<<30)
	must.NoError(t, err)
	calls := strings.Join(f.said(t), "")
	content, err := os.ReadFile(dst)
	must.NoError(t, err)
	t.Logf("needs its base: %v", shared)
	if shared {
		must.StrContains(t, calls, "<create>")
		must.SliceEmpty(t, content)
		return
	}
	must.StrContains(t, calls, "<resize>")
	must.Eq(t, head, content)
}

// A name is never an option or a protocol, and qemu-img never guesses a format.
func TestArgs_NameTheFormat(t *testing.T) {
	for _, name := range []string{
		"-f", "--help", "nbd:127.0.0.1:10809", "json:{}", "fat:rw:dir", "two words, a='b'", "$(exit 1)", "a\\b*", "日本",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeTool(t, `args "$PWD" "$@"
case "$1" in info) info ;; esac`)
			f.file(t, name, qcow2Head(3, nil))
			t.Chdir(f.dir)

			_, err := f.Inspect(t.Context(), name, "qcow2")
			must.NoError(t, err)
			must.NoError(t, f.Convert(t.Context(), name, "qcow2", name+".base", 1<<30))
			must.NoError(t, os.WriteFile(name+".base", qcow2Head(3, nil), 0o600))
			f.reflink = func(*os.File, *os.File) error { return nil }
			_, err = f.Clone(t.Context(), name+".base", name+".clone", 20<<30)
			must.NoError(t, err)
			f.reflink = func(*os.File, *os.File) error { return unix.EOPNOTSUPP }
			_, err = f.Clone(t.Context(), name+".base", name+".layer", 20<<30)
			must.NoError(t, err)

			calls := f.said(t)
			must.Len(t, 7, calls)
			// The first two are the directory of the files and the command.
			want := [][]string{
				{"info", "--output=json", "-f", "qcow2", name},
				{"info", "--output=json", "-f", "qcow2", name},
				{"convert", "-q", "-f", "qcow2", "-O", "qcow2", name, name + ".base"},
				{"info", "--output=json", "-f", "qcow2", name + ".base"},
				{"resize", "-q", "-f", "qcow2", name + ".clone", "21474836480"},
				{"info", "--output=json", "-f", "qcow2", name + ".base"},
				{"create", "-q", "-f", "qcow2", "-b", name + ".base", "-F", "qcow2", name + ".layer", "21474836480"},
			}
			for i, args := range want {
				line := "<" + f.dir + "> "
				for n, arg := range args {
					if strings.HasPrefix(arg, name) && n >= 4 {
						arg = f.dir + "/" + arg
					}
					line += "<" + arg + "> "
				}
				must.Eq(t, line, calls[i])
			}
		})
	}
}

// limitsOf reads the soft and hard limits that a program showed.
func limitsOf(lines []string) map[string][2]string {
	limits := map[string][2]string{}
	for _, name := range []string{"Max address space", "Max cpu time", "Max core file size", "Max file size"} {
		for _, line := range lines {
			if rest, ok := strings.CutPrefix(line, name); ok {
				values := strings.Fields(rest)
				limits[name] = [2]string{values[0], values[1]}
			}
		}
	}
	return limits
}

func TestRun_Limits(t *testing.T) {
	t.Run("set before the program starts", func(t *testing.T) {
		// The program looks at its limits first of all.
		f := newFakeTool(t, `cat /proc/self/limits > "$own/pipe"
[ "$1" = info ] && info; exit 0`)
		image := f.file(t, "image", qcow2Head(3, nil))
		want := map[string][2]string{
			"Max address space":  {"1073741824", "1073741824"},
			"Max cpu time":       {"600", "605"},
			"Max core file size": {"0", "0"},
			"Max file size":      {"0", "0"}, // it only reads
		}

		for range 20 {
			_, err := f.Inspect(t.Context(), image, "qcow2")
			must.NoError(t, err)
			must.Eq(t, want, limitsOf(f.said(t)))
		}

		// The file of a conversion: what the caller can spare, but never more than a
		// disk of this size needs. Half a sector less is a sector less.
		most := int64(diskFileLimit(117440512))
		for i, tc := range []struct{ maxBytes, limit int64 }{
			{1 << 20, 1 << 20}, {1<<20 + 511, 1 << 20}, {most, most}, {1 << 60, most},
		} {
			must.NoError(t, f.Convert(t.Context(), image, "qcow2", filepath.Join(f.dir, strconv.Itoa(i)), tc.maxBytes))
			lines := f.said(t)
			limit := strconv.FormatInt(tc.limit, 10)
			want["Max file size"] = [2]string{limit, limit}
			must.Eq(t, want, limitsOf(lines[len(lines)/2:]))
		}
	})

	t.Run("environment", func(t *testing.T) {
		t.Setenv("NORCA_TEST_SECRET", "hunter2")
		f := newFakeTool(t, `env > "$own/pipe"; info`)
		_, err := f.Inspect(t.Context(), f.file(t, "image", qcow2Head(3, nil)), "qcow2")
		must.NoError(t, err)
		env := f.said(t)
		must.SliceContains(t, env, "MALLOC_ARENA_MAX=2")
		must.StrNotContains(t, strings.Join(env, "\n"), "NORCA_TEST_SECRET")
	})

	for _, stream := range []string{"&1", "&2"} {
		t.Run("text on "+stream, func(t *testing.T) {
			f := newFakeTool(t, `args "$@"; exec yes >`+stream)
			_, err := f.Inspect(t.Context(), f.file(t, "image", qcow2Head(3, nil)), "qcow2")
			must.ErrorContains(t, err, "more than 1.0 MiB of text")
			must.Less(t, 2000, len(err.Error()))
		})
	}

	t.Run("text up to the limit", func(t *testing.T) {
		f := newFakeTool(t, fakeWork)
		image := f.file(t, "image", qcow2Head(3, nil))
		f.limits.text = len(goodInfo)
		_, err := f.Inspect(t.Context(), image, "qcow2")
		must.NoError(t, err)
		f.limits.text--
		_, err = f.Inspect(t.Context(), image, "qcow2")
		must.ErrorContains(t, err, "of text")
		must.False(t, errors.Is(err, virt.ErrBadImage)) // the image is good
	})

	t.Run("file", func(t *testing.T) {
		// 1 MiB more than a disk of 1 MiB can need. There is space enough, so it is
		// not the pool that is named.
		f := newFakeTool(t, `[ "$1" = info ] && info && exit; exec head -c 18875392 /dev/zero > "$last"`)
		f.says(t, strings.Replace(goodInfo, "117440512", "1048576", 1))
		dst := filepath.Join(f.dir, "dst")
		err := f.Convert(t.Context(), f.file(t, "image", qcow2Head(3, nil)), "qcow2", dst, 1<<40)
		must.ErrorContains(t, err, "wrote a file of more than 17 MiB")
		must.FileNotExists(t, dst)
	})

	t.Run("CPU time", func(t *testing.T) {
		f := newFakeTool(t, `args "$@"; while :; do :; done`)
		f.limits.cpu = time.Second
		_, err := f.Inspect(t.Context(), f.file(t, "image", qcow2Head(3, nil)), "qcow2")
		must.ErrorContains(t, err, "more than 1s of CPU time")
	})

	t.Run("time", func(t *testing.T) {
		f := newFakeTool(t, `exec sleep 1000`)
		f.limits.short = 100 * time.Millisecond
		_, err := f.Inspect(t.Context(), f.file(t, "image", qcow2Head(3, nil)), "qcow2")
		must.ErrorContains(t, err, "qemu-img info took longer than 100ms")
	})

	t.Run("time of a conversion", func(t *testing.T) {
		f := newFakeTool(t, `args "$@"; [ "$1" = info ] && info && exit; exec sleep 1000`)
		f.limits.long = 100 * time.Millisecond
		err := f.Convert(t.Context(), f.file(t, "image", qcow2Head(3, nil)), "qcow2", filepath.Join(f.dir, "dst"), 1<<30)
		must.ErrorContains(t, err, "qemu-img convert took longer than 100ms")
	})

	t.Run("context", func(t *testing.T) {
		// The program has a child that holds its output open.
		f := newFakeTool(t, `sleep 1000 & say "$$ $!"; wait`)
		image := f.file(t, "image", qcow2Head(3, nil))
		f.limits.short = time.Hour
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		done := make(chan error, 1)
		go func() {
			_, err := f.Inspect(ctx, image, "qcow2")
			done <- err
		}()
		pids := strings.Fields(f.waitSaid(t)[0])
		must.Len(t, 2, pids)
		must.True(t, processRuns(t, pids[1]))
		cancel()
		select {
		case err := <-done:
			must.ErrorIs(t, err, context.Canceled)
		case <-time.After(time.Minute):
			t.Fatal("the call did not end with its context")
		}
		must.False(t, processRuns(t, pids[0]))
		waitUntil(t, "the child is gone", func() bool { return !processRuns(t, pids[1]) })

		// A caller that has already gone starts nothing.
		_, err := f.Inspect(ctx, image, "qcow2")
		must.ErrorIs(t, err, context.Canceled)
		must.SliceEmpty(t, f.said(t))
	})

	t.Run("child after a good end", func(t *testing.T) {
		f := newFakeTool(t, `sleep 1000 & say "$!"; info`)
		size, err := f.Inspect(t.Context(), f.file(t, "image", qcow2Head(3, nil)), "qcow2")
		must.NoError(t, err)
		must.Eq(t, 117440512, size)
		child := f.said(t)[0]
		waitUntil(t, "the child is gone", func() bool { return !processRuns(t, child) })
	})
}

func TestRun_NotInstalled(t *testing.T) {
	images := NewImages(filepath.Join(t.TempDir(), "qemu-img"))
	image := filepath.Join(t.TempDir(), "image")
	must.NoError(t, os.WriteFile(image, make([]byte, 512), 0o600))
	_, err := images.Inspect(t.Context(), image, "raw")
	must.ErrorContains(t, err, "qemu-img")
	must.ErrorIs(t, err, fs.ErrNotExist)
}

// The program can be installed or removed while the agent runs.
func TestCheck_NotInstalled(t *testing.T) {
	images := NewImages("qemu-img")
	f := newFakeTool(t, `args "$@"`)
	t.Setenv("PATH", t.TempDir())
	for range 2 {
		must.EqError(t, images.Check(t.Context()),
			"qemu-img is missing: install the package qemu-utils on Debian, or qemu-img on Red Hat and Alpine")
	}
	t.Setenv("PATH", filepath.Dir(f.program))
	must.NoError(t, images.Check(t.Context()))
	must.Eq(t, []string{"<--version> "}, f.said(t))

	must.NoError(t, os.Remove(f.program))
	must.ErrorContains(t, images.Check(t.Context()), "qemu-img is missing")
}

// A program that is there can still be of no use, for example without one of its libraries.
func TestCheck_DoesNotRun(t *testing.T) {
	f := newFakeTool(t, `echo "cannot open libaio.so.1" >&2; exit 127`)
	err := f.Check(t.Context())
	must.ErrorContains(t, err, "qemu-img does not run")
	must.ErrorContains(t, err, "cannot open libaio.so.1")
}

// The program has no own guard when the agent is killed, so the kernel ends it.
func TestRun_AgentIsKilled(t *testing.T) {
	const variable = "NORCA_TEST_IMAGE_AGENT"
	if program, ok := os.LookupEnv(variable); ok {
		_, err := NewImages(program).Inspect(t.Context(), program+".image", "raw")
		t.Fatalf("this process should be killed before the program ends: %v", err)
	}

	f := newFakeTool(t, `say "$$"; exec sleep 1000`)
	must.NoError(t, os.WriteFile(f.program+".image", make([]byte, 512), 0o600))
	exe, err := os.Executable()
	must.NoError(t, err)
	agent := exec.Command(exe, "-test.run=^TestRun_AgentIsKilled$")
	agent.Env = append(os.Environ(), variable+"="+f.program)
	must.NoError(t, agent.Start())
	defer func() { _ = agent.Process.Kill() }()

	pid := f.waitSaid(t)[0]
	must.True(t, processRuns(t, pid))
	must.NoError(t, agent.Process.Kill())
	must.Error(t, agent.Wait())
	waitUntil(t, "the program is gone", func() bool { return !processRuns(t, pid) })
}
