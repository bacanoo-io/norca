// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package qemu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"github.com/dustin/go-humanize"
	"golang.org/x/sys/unix"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

var _ virt.DiskFormat = (*Images)(nil)

// Images makes qcow2 disks with qemu-img. An image is taken as hostile until
// Convert made a disk from it: it may be one file only, and qemu-img reads it
// with limits (toolLimits).
//
// The new files belong to the user of the agent, and only that one can read
// them. Who runs QEMU as another user has to give it the files.
type Images struct {
	program string
	limits  toolLimits
	reflink func(dst, src *os.File) error
	sync    func(*os.File) error
}

// NewImages uses this qemu-img, a path or a name to look for in PATH.
func NewImages(qemuImg string) *Images {
	return &Images{program: qemuImg, limits: defaultToolLimits, reflink: reflinkFile, sync: (*os.File).Sync}
}

func (m *Images) Name() string { return formatQcow2 }

// Check runs qemu-img as the other calls do. So it also finds one that cannot start, for
// example because of a library or of the limits.
func (m *Images) Check(ctx context.Context) error {
	_, err := m.run(ctx, toolCall{dir: "/", args: []string{"--version"}, time: m.limits.short})
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return errors.New("qemu-img is missing: install the package qemu-utils on Debian, or qemu-img on Red Hat and Alpine")
	case err != nil:
		return fmt.Errorf("qemu-img does not run: %w", err)
	}
	return nil
}

func (m *Images) Inspect(ctx context.Context, path, format string) (int64, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return 0, err
	}
	size, err := m.inspect(ctx, path, format)
	if err != nil {
		return 0, fmt.Errorf("image %s: %w", path, err)
	}
	return size, nil
}

func (m *Images) inspect(ctx context.Context, path, format string) (int64, error) {
	head, err := imageHead(path)
	if err != nil {
		return 0, err
	}
	if err := checkHeader(head, format); err != nil {
		return 0, fmt.Errorf("%w: %w", virt.ErrBadImage, err)
	}
	answer, err := m.run(ctx, toolCall{
		dir:  filepath.Dir(path),
		args: []string{"info", "--output=json", "-f", format, path},
		time: m.limits.short,
		file: 0, // it only reads
	})
	if err != nil {
		return 0, err
	}
	size, err := checkInfo(answer, format)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", virt.ErrBadImage, err)
	}
	return size, nil
}

// imageHead returns the start of an image. It opens neither a link nor
// something that is not a file, as a pipe that would wait for ever.
func imageHead(path string) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("it is not a file")
	}
	return io.ReadAll(io.LimitReader(file, imageHeadSize))
}

// Convert looks at src itself before it reads it, so a caller that did not ask
// Inspect gets no worse disk.
func (m *Images) Convert(ctx context.Context, src, srcFormat, dst string, maxBytes int64) error {
	if maxBytes <= 0 {
		return fmt.Errorf("the space for a disk has to be above 0, not %d bytes", maxBytes)
	}
	size, err := m.Inspect(ctx, src, srcFormat)
	if err != nil {
		return err
	}
	src, dst, err = absolute(src, dst)
	if err != nil {
		return err
	}

	// The size that a guest sees is the choice of the image, so it cannot be the
	// only limit. It is no reason to refuse either: most images are mostly empty.
	limit := min(diskFileLimit(size), uint64(maxBytes))
	return m.newDisk(ctx, dst, func(*os.File) error {
		_, err := m.run(ctx, toolCall{
			dir:  filepath.Dir(dst),
			args: []string{"convert", "-q", "-f", srcFormat, "-O", formatQcow2, src, dst},
			time: m.limits.long,
			file: limit,
		})
		if errors.Is(err, errToolFile) && limit == uint64(maxBytes) {
			return fmt.Errorf("the image %s needs more than the pool can give (%w): a guest sees %s, and the file of the disk may have %s",
				src, virt.ErrNeedsMore, humanize.IBytes(uint64(size)), humanize.IBytes(limit))
		}
		return err
	})
}

// Clone copies base with a reflink. The copy shares its blocks with base only
// inside of the file system, so base can go. Where the file system has no
// reflinks, the disk becomes a layer above base, and shared is true.
func (m *Images) Clone(ctx context.Context, base, dst string, size int64) (shared bool, err error) {
	least, err := m.Inspect(ctx, base, formatQcow2)
	if err != nil {
		return false, err
	}
	// A disk has whole sectors. A size next to the largest number is below zero
	// after this.
	size = (size + 511) &^ 511
	if size < least {
		return false, fmt.Errorf("a disk of %d bytes is smaller than its image with %d bytes (%s)",
			size, least, humanize.IBytes(uint64(least)))
	}
	base, dst, err = absolute(base, dst)
	if err != nil {
		return false, err
	}
	err = m.newDisk(ctx, dst, func(file *os.File) error {
		shared, err = m.clone(ctx, base, dst, file, size, least)
		return err
	})
	return shared && err == nil, err
}

func (m *Images) clone(ctx context.Context, base, dst string, file *os.File, size, least int64) (shared bool, err error) {
	src, err := os.Open(base)
	if err != nil {
		return false, err
	}
	defer src.Close()

	call := toolCall{dir: filepath.Dir(dst), time: m.limits.short, file: diskFileLimit(size)}
	bytes := strconv.FormatInt(size, 10)

	err = m.reflink(file, src)
	switch {
	case hasNoReflink(err):
		// The name of base is written into dst. It is a full one, so that dst can be
		// moved to another directory.
		call.args = []string{"create", "-q", "-f", formatQcow2, "-b", base, "-F", formatQcow2, dst, bytes}
		_, err = m.run(ctx, call)
		return true, err
	case err != nil:
		return false, fmt.Errorf("cloning %s: %w", base, err)
	case size == least:
		return false, nil
	}
	call.args = []string{"resize", "-q", "-f", formatQcow2, dst, bytes}
	_, err = m.run(ctx, call)
	return false, err
}

func (m *Images) run(ctx context.Context, c toolCall) ([]byte, error) {
	program, err := exec.LookPath(m.program)
	if err != nil {
		return nil, fmt.Errorf("looking for qemu-img: %w", err)
	}
	// The program runs in another directory.
	if program, err = filepath.Abs(program); err != nil {
		return nil, err
	}
	return m.limits.run(ctx, program, c)
}

// absolute makes full paths. For qemu-img a name that begins with "-" is an
// option, and one with a ":" can be a protocol, for example "nbd:host:port". A
// name that begins with "/" is neither.
func absolute(a, b string) (string, string, error) {
	a, errA := filepath.Abs(a)
	b, errB := filepath.Abs(b)
	return a, b, errors.Join(errA, errB)
}

// newDisk makes the file of a new disk and lets write fill it. After an error the
// file is gone again.
//
// The file is there before qemu-img writes into it. So nothing is written over,
// and at no time can another user open it: qemu-img itself would make a file that
// everybody can read.
func (m *Images) newDisk(ctx context.Context, path string, write func(file *os.File) error) error {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err = write(file); err == nil {
		err = m.syncAndClose(ctx, file)
	} else {
		_ = file.Close()
	}
	if err != nil {
		return fmt.Errorf("making the disk %s: %w", path, errors.Join(err, os.Remove(path)))
	}
	return nil
}

// syncAndClose returns when the content of a file is on the disk: qemu-img leaves
// it in the memory of the host. The caller gives the file its name next, and
// after a loss of power a half file would have it.
//
// Nothing can stop a sync. If ctx ends, it goes on alone and the caller does not
// wait. The file has no name any more then, and its space is free after the sync.
func (m *Images) syncAndClose(ctx context.Context, file *os.File) error {
	done := make(chan error, 1)
	go func(sync func(*os.File) error) {
		done <- errors.Join(sync(file), file.Close())
	}(m.sync)
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// reflinkFile makes dst share all blocks with src.
func reflinkFile(dst, src *os.File) error {
	return os.NewSyscallError("ioctl", unix.IoctlFileClone(int(dst.Fd()), int(src.Fd())))
}

// hasNoReflink says if an error of reflinkFile means that these two files
// cannot share blocks. Other errors, as a full disk, stay errors.
func hasNoReflink(err error) bool {
	for _, no := range []error{unix.EOPNOTSUPP, unix.ENOTTY, unix.EINVAL, unix.EXDEV, unix.ENOSYS} {
		if errors.Is(err, no) {
			return true
		}
	}
	return false
}
