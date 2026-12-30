// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"encoding/binary"
	"math"
	"strings"
	"testing"

	"github.com/shoenig/test/must"
)

// qcow2Head is the start of a good qcow2 file with a change in it.
func qcow2Head(version uint32, change func(h []byte)) []byte {
	h := make([]byte, 512)
	copy(h, "QFI\xfb")
	binary.BigEndian.PutUint32(h[4:], version)
	binary.BigEndian.PutUint32(h[20:], 16)    // cluster bits
	binary.BigEndian.PutUint64(h[24:], 1<<30) // size
	if version >= 3 {
		binary.BigEndian.PutUint64(h[72:], 1<<3) // the kind of compression, which is allowed
	}
	if change != nil {
		change(h)
	}
	return h
}

// Changes that make an image refer to other files, or that make it unreadable.
func withBackingFile(h []byte) { binary.BigEndian.PutUint64(h[8:], 0x200) }
func withDataFile(h []byte)    { h[79] |= 1 << 2 }
func withEncryption(h []byte)  { binary.BigEndian.PutUint32(h[32:], 2) }

func TestCheckHeader(t *testing.T) {
	for _, tc := range []struct {
		name, format string
		head         []byte
		err          string // empty: good
	}{
		{"version 2", "qcow2", qcow2Head(2, nil), ""},
		{"version 3", "qcow2", qcow2Head(3, nil), ""},
		// In version 2 these bytes belong to nobody.
		{"version 2 has no features", "qcow2", qcow2Head(2, withDataFile), ""},
		{"backing file", "qcow2", qcow2Head(3, withBackingFile), "backing file"},
		{"backing file, version 2", "qcow2", qcow2Head(2, withBackingFile), "backing file"},
		{"data file", "qcow2", qcow2Head(3, withDataFile), "data file"},
		{"encryption", "qcow2", qcow2Head(3, withEncryption), "encrypted"},
		{"old version", "qcow2", qcow2Head(1, nil), "version 1"},
		{"new version", "qcow2", qcow2Head(4, nil), "version 4"},
		{"cut off", "qcow2", qcow2Head(3, nil)[:79], "too short"},
		{"only the magic", "qcow2", []byte("QFI\xfb"), "too short"},
		{"another format", "qcow2", append([]byte("KDMV"), make([]byte, 100)...), "not a qcow2 image"},
		{"empty", "qcow2", nil, "not a qcow2 image"},

		{"raw", "raw", make([]byte, 512), ""},
		{"raw, very small", "raw", []byte{1}, ""},
		{"raw, but it is qcow2", "raw", qcow2Head(3, nil), "is qcow2"},

		{"format that is not supported", "vmdk", []byte("KDMV"), `format "vmdk"`},
		{"directory of the host", "vvfat", nil, `format "vvfat"`},
		{"more than a format", "raw,readonly=on", nil, "only qcow2 and raw"},
		{"no format", "", qcow2Head(3, nil), "only qcow2 and raw"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkHeader(tc.head, tc.format)
			if tc.err == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.err)
		})
	}
}

// goodInfo is what qemu-img says about a good image.
const goodInfo = `{
    "children": [
        {
            "name": "file",
            "info": {
                "children": [],
                "virtual-size": 21233664,
                "filename": "/pool/image",
                "format": "file",
                "actual-size": 21237760,
                "format-specific": {"type": "file", "data": {}},
                "dirty-flag": false
            }
        }
    ],
    "virtual-size": 117440512,
    "filename": "/pool/image",
    "cluster-size": 65536,
    "format": "qcow2",
    "actual-size": 21237760,
    "format-specific": {
        "type": "qcow2",
        "data": {"compat": "1.1", "compression-type": "zlib", "lazy-refcounts": false, "refcount-bits": 16, "corrupt": false, "extended-l2": false}
    },
    "dirty-flag": false
}`

// infoWith adds a field in front of the others.
func infoWith(field string) string { return strings.Replace(goodInfo, "{", "{"+field+",", 1) }

func TestCheckInfo(t *testing.T) {
	const raw = `{"virtual-size": 512, "filename": "/pool/image", "format": "raw", "actual-size": 4096, "dirty-flag": false}`

	for _, tc := range []struct {
		name, format, info string
		size               int64
		err                string
	}{
		{"qcow2", "qcow2", goodInfo, 117440512, ""},
		{"raw", "raw", raw, 512, ""},
		{"backing file", "qcow2", infoWith(`"backing-filename": "/etc/shadow"`), 0, "backing file"},
		{"full backing file", "qcow2", infoWith(`"full-backing-filename": "/etc/shadow"`), 0, "backing file"},
		{"data file", "qcow2", strings.Replace(goodInfo, `"compat"`, `"data-file": "/etc/shadow", "compat"`, 1), 0, "data file"},
		{"encrypted", "qcow2", infoWith(`"encrypted": true`), 0, "encrypted"},
		{"kind of encryption", "qcow2", strings.Replace(goodInfo, `"compat"`, `"encrypt": {"format": "luks"}, "compat"`, 1), 0, "encrypted"},
		{"further file", "qcow2", strings.Replace(goodInfo, `"name": "file"`, `"name": "extents.0"`, 1), 0, "further file"},
		{"other format", "qcow2", raw, 0, `format "raw"`},
		{"no size", "raw", strings.Replace(raw, "512", "0", 1), 0, "empty"},
		{"size below zero", "raw", strings.Replace(raw, "512", "-512", 1), 0, "empty"},
		{"size too large", "raw", strings.Replace(raw, "512", "9223372036854775808", 1), 0, "answer of qemu-img"},
		{"no answer", "raw", "", 0, "answer of qemu-img"},
		{"half an answer", "qcow2", goodInfo[:200], 0, "answer of qemu-img"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			size, err := checkInfo([]byte(tc.info), tc.format)
			must.Eq(t, tc.size, size)
			if tc.err == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.err)
			// A name in an image is the choice of a stranger.
			must.StrNotContains(t, err.Error(), "shadow")
		})
	}
}

func TestDiskFileLimit(t *testing.T) {
	// A full disk needs its content and tables: 8 bytes in the table and 2 in the
	// counters for each 64 KiB.
	for _, size := range []int64{1, 1 << 20, 10 << 30, 64 << 40} {
		must.Greater(t, uint64(size+size/(64<<10)*10+1<<20), diskFileLimit(size))
	}
	must.Less(t, 2<<30, diskFileLimit(1<<30))
	must.Greater(t, uint64(math.MaxInt64), diskFileLimit(math.MaxInt64))
}

func TestToolText(t *testing.T) {
	must.Eq(t, "qemu-img: Could not open", toolText([]byte("\nqemu-img: Could not open\n")))
	// The text can have parts of the image in it.
	must.Eq(t, "a [31mred b", toolText([]byte("a\x1b[31mred\n\x00\xff\u202eb")))
	must.Eq(t, maxToolText, len(toolText([]byte(strings.Repeat("x", 10000)))))
}
