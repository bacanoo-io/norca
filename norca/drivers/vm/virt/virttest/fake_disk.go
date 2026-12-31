// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virttest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

var _ virt.DiskFormat = (*Disks)(nil)

// Disks is a disk format in small real files, so a test can look into the
// directory. A disk is one line with its virtual size, and then the content of
// its image. Every other file is an image, whatever its format is called, and
// its virtual size is that of the file.
type Disks struct {
	*faults

	// Shared is what Clone says about the new disk. Set it before the first call.
	Shared bool
}

const (
	diskFormat = "qcow2" // the memory of a VM depends on this name
	diskHeader = "fake disk of %d bytes"
)

// NewDisks returns a disk format whose clones need no base.
func NewDisks() *Disks {
	return &Disks{faults: newFaults(reflect.TypeFor[virt.DiskFormat]())}
}

func (d *Disks) Name() string { return diskFormat }

func (d *Disks) Check(ctx context.Context) error {
	return d.do(ctx, "Check", func() error { return nil })
}

func (d *Disks) Inspect(ctx context.Context, path, _ string) (int64, error) {
	return answer(ctx, d.faults, "Inspect", func() (int64, error) {
		size, _, _, err := readDisk(path)
		return size, err
	})
}

func (d *Disks) Convert(ctx context.Context, src, _, dst string, maxBytes int64) error {
	return d.do(ctx, "Convert", func() error {
		size, content, _, err := readDisk(src)
		if err != nil {
			return err
		}
		data := diskData(size, content)
		if need := int64(len(data)); need > maxBytes {
			return fmt.Errorf("%w: the disk of %s needs %d bytes, and it may take %d", virt.ErrNeedsMore, src, need, maxBytes)
		}
		return writeDisk(dst, data)
	})
}

func (d *Disks) Clone(ctx context.Context, base, dst string, size int64) (bool, error) {
	return answer(ctx, d.faults, "Clone", func() (bool, error) {
		least, content, made, err := readDisk(base)
		if err != nil {
			return false, err
		}
		if !made {
			return false, fmt.Errorf("%s is an image and was not converted to a disk", base)
		}
		if size < least {
			return false, fmt.Errorf("a disk of %d bytes is smaller than its image with %d bytes", size, least)
		}
		return d.Shared, writeDisk(dst, diskData(size, content))
	})
}

// readDisk also says if the file is a disk that this fake made.
func readDisk(path string) (size int64, content []byte, made bool, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, nil, false, err
	}
	header, content, _ := bytes.Cut(data, []byte("\n"))
	if _, err := fmt.Sscanf(string(header), diskHeader, &size); err != nil {
		return int64(len(data)), data, false, nil
	}
	return size, content, true, nil
}

func diskData(size int64, content []byte) []byte {
	return append(fmt.Appendf(nil, diskHeader+"\n", size), content...)
}

func writeDisk(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err = errors.Join(err, file.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}
