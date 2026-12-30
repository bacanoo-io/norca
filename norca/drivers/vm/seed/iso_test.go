// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package seed

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// isoImage is what the small reader of these tests finds. It checks all that
// ECMA-119 and Rock Ridge say about the parts that the writer uses.
type isoImage struct {
	label string
	files map[string]isoEntry
}

var isoNamePattern = regexp.MustCompile(`^[A-Z0-9_]{1,8}\.[A-Z0-9_]{0,3};1$`)

type isoEntry struct {
	isoName string
	mode    uint32
	links   uint32
	content []byte
}

func (i *isoImage) names() []string {
	names := []string{}
	for name := range i.files {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (i *isoImage) data(t *testing.T, name string) []byte {
	t.Helper()
	must.MapContainsKey(t, i.files, name)
	return i.files[name].content
}

func read32(t *testing.T, b []byte) uint32 {
	t.Helper()
	v := binary.LittleEndian.Uint32(b)
	must.Eq(t, v, binary.BigEndian.Uint32(b[4:]))
	return v
}

func read16(t *testing.T, b []byte) uint16 {
	t.Helper()
	v := binary.LittleEndian.Uint16(b)
	must.Eq(t, v, binary.BigEndian.Uint16(b[2:]))
	return v
}

func readISO(t *testing.T, image []byte) *isoImage {
	t.Helper()
	must.Positive(t, len(image))
	must.Eq(t, 0, len(image)%2048)
	sector := func(n uint32) []byte { return image[n*2048:][:2048] }
	must.Eq(t, make([]byte, 16*2048), image[:16*2048])

	pvd, end := sector(16), sector(17)
	must.Eq(t, "\x01CD001\x01\x00", string(pvd[:8]))
	must.Eq(t, "\xffCD001\x01", string(end[:7]))
	must.Eq(t, make([]byte, 2041), end[7:])
	must.Eq(t, uint32(len(image)/2048), read32(t, pvd[80:]))
	must.Eq(t, 1, read16(t, pvd[120:]))
	must.Eq(t, 1, read16(t, pvd[124:]))
	must.Eq(t, 2048, read16(t, pvd[128:]))
	must.Eq(t, 1, pvd[881])
	for _, text := range [][]byte{pvd[8:40], pvd[190:813]} {
		must.Eq(t, "", strings.Trim(string(text), " ABCDEFGHIJKLMNOPQRSTUVWXYZ"))
	}
	for _, at := range []int{813, 830, 847, 864} { // times: 16 digits and the zone
		must.Eq(t, "", strings.Trim(string(pvd[at:at+16]), "0123456789"))
		must.Eq(t, 0, pvd[at+16])
	}

	// Both path tables have the root directory only.
	root := pvd[156:190]
	rootAt, rootSize := read32(t, root[2:]), read32(t, root[10:])
	must.Eq(t, 10, read32(t, pvd[132:]))
	little, big := sector(binary.LittleEndian.Uint32(pvd[140:])), sector(binary.BigEndian.Uint32(pvd[148:]))
	must.Eq(t, []byte{1, 0}, little[:2])
	must.Eq(t, []byte{1, 0}, big[:2])
	must.Eq(t, rootAt, binary.LittleEndian.Uint32(little[2:]))
	must.Eq(t, rootAt, binary.BigEndian.Uint32(big[2:]))
	must.Eq(t, []byte{1, 0, 0, 0}, little[6:10])
	must.Eq(t, []byte{0, 1, 0, 0}, big[6:10])

	img := &isoImage{label: strings.TrimRight(string(pvd[40:72]), " "), files: map[string]isoEntry{}}
	must.Eq(t, 2048, rootSize)
	var isoNames []string
	used := map[uint32]bool{16: true, 17: true, rootAt: true}
	dir := sector(rootAt)
	for n := 0; dir[0] != 0; n++ {
		record := dir[:dir[0]]
		dir = dir[dir[0]:]
		must.Eq(t, 0, len(record)%2)
		must.Eq(t, 1, read16(t, record[28:]))
		must.Eq(t, []byte{80, 1, 1, 0, 0, 0, 0}, record[18:25])
		at, size := read32(t, record[2:]), read32(t, record[10:])
		name := string(record[33:][:record[32]])
		use := record[33+int(record[32]):]
		if record[32]%2 == 0 {
			use = use[1:]
		}
		rock := readRock(t, use, sector)
		if n < 2 { // the directory itself and the one above, which is the same
			must.Eq(t, string([]byte{byte(n)}), name)
			must.Eq(t, 2, record[25])
			must.Eq(t, rootAt, at)
			must.Eq(t, rootSize, size)
			must.Eq(t, 0o040500, rock.mode)
			must.Eq(t, n == 0, rock.marked) // SP and ER only in the first record of the root
			must.Eq(t, n == 0, rock.extension)
			continue
		}
		must.Eq(t, 0, record[25])
		must.RegexMatch(t, isoNamePattern, name)
		isoNames = append(isoNames, name)
		for s := at; s < at+(size+2047)/2048; s++ {
			must.MapNotContainsKey(t, used, s)
			used[s] = true
		}
		must.MapNotContainsKey(t, img.files, rock.name)
		content := image[at*2048:][:size]
		if rest := size % 2048; rest != 0 {
			must.Eq(t, make([]byte, 2048-rest), image[at*2048+size:][:2048-rest])
		}
		img.files[rock.name] = isoEntry{isoName: name, mode: rock.mode, links: rock.links, content: content}
	}
	must.Eq(t, make([]byte, len(dir)), dir)
	must.True(t, slices.IsSorted(isoNames))
	must.Eq(t, len(isoNames), len(slices.Compact(isoNames)))
	return img
}

type rockEntry struct {
	marked, extension bool
	mode, links       uint32
	name              string
}

func readRock(t *testing.T, use []byte, sector func(uint32) []byte) rockEntry {
	t.Helper()
	var e rockEntry
	for len(use) > 1 {
		field := use[:use[2]]
		use = use[use[2]:]
		must.Eq(t, 1, field[3])
		switch string(field[:2]) {
		case "SP":
			must.Eq(t, []byte{7, 1, 0xbe, 0xef, 0}, field[2:])
			e.marked = true
		case "CE":
			more := sector(read32(t, field[4:]))[read32(t, field[12:]):][:read32(t, field[20:])]
			e.extension = readRock(t, more, sector).extension
		case "ER":
			id, text, source := int(field[4]), int(field[5]), int(field[6])
			must.Eq(t, 1, field[7])
			must.Eq(t, "RRIP_1991A", string(field[8:8+id]))
			must.Eq(t, len(field), 8+id+text+source)
			e.extension = true
		case "PX":
			must.Eq(t, 36, len(field))
			e.mode, e.links = read32(t, field[4:]), read32(t, field[12:])
			must.Eq(t, 0, read32(t, field[20:]))
			must.Eq(t, 0, read32(t, field[28:]))
		case "TF":
			must.Eq(t, 0x0e, field[4])
			must.Eq(t, bytes.Repeat([]byte{80, 1, 1, 0, 0, 0, 0}, 3), field[5:])
		case "NM":
			must.Eq(t, 0, field[4])
			e.name = string(field[5:])
		default:
			t.Fatalf("field %q", field[:2])
		}
	}
	return e
}

func TestWriteISO(t *testing.T) {
	ci.Parallel(t)
	files := []isoFile{
		{"user-data", "USER_DAT.;1", bytes.Repeat([]byte("u"), 2048)},
		{"a.tar", "A.TAR;1", bytes.Repeat([]byte("a"), 2049)},
		{"one", "ONE.;1", []byte("1")},
	}
	var buf bytes.Buffer
	must.NoError(t, writeISO(&buf, "cidata", files))
	img := readISO(t, buf.Bytes())
	must.Eq(t, "cidata", img.label)
	must.Eq(t, []string{"a.tar", "one", "user-data"}, img.names())
	for _, f := range files {
		got := img.files[f.name]
		must.Eq(t, f.data, got.content)
		must.Eq(t, f.isoName, got.isoName)
		must.Eq(t, 0o100400, got.mode) // only root reads it, wherever it is mounted
		must.Eq(t, 1, got.links)
	}
}

func TestWriteISO_Refuses(t *testing.T) {
	ci.Parallel(t)
	var many []isoFile
	for i := range 30 {
		many = append(many, isoFile{fmt.Sprintf("file-%d", i), fmt.Sprintf("FILE_%d.;1", i), []byte("1")})
	}
	for name, files := range map[string][]isoFile{
		"two with one name":         {{"a", "A.;1", []byte("1")}, {"b", "A.;1", []byte("2")}},
		"directory over one sector": many,
		"record that is too long":   {{strings.Repeat("a", 200), "A.;1", []byte("1")}},
	} {
		var buf bytes.Buffer
		must.Error(t, writeISO(&buf, "cidata", files), must.Sprint(name))
		must.Eq(t, 0, buf.Len())
	}
	must.Error(t, writeISO(io.Discard, strings.Repeat("x", 33), many[:1]))
	must.NoError(t, writeISO(io.Discard, strings.Repeat("x", 32), many[:1]))
}
