// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package hostnet

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/shoenig/test/must"
)

const testID = virt.VMID("norca-8f2c1a9e-5b7d-4c3e-9a10-6d4e2b8f7c55-vm")

func TestDeviceNames(t *testing.T) {
	tap, pair := deviceNames(testID, "main")
	must.RegexMatch(t, regexp.MustCompile(`^nt[0-9a-f]{8}$`), tap)
	must.Eq(t, "nv"+tap[2:], pair)
	again, _ := deviceNames(testID, "main")
	must.Eq(t, tap, again)

	// Two VMs of one allocation, and two cards of one VM.
	seen := map[string]bool{tap: true}
	for _, other := range [][2]string{{string(testID) + "2", "main"}, {string(testID), "storage"}, {string(testID) + "m", "ain"}} {
		tap, _ := deviceNames(virt.VMID(other[0]), other[1])
		must.False(t, seen[tap])
		seen[tap] = true
	}
}

func TestRecords(t *testing.T) {
	r := records{filepath.Join(t.TempDir(), "not", "there")}
	none, err := r.read(testID, "main")
	must.NoError(t, err)
	must.Nil(t, none)
	all, damaged, err := r.all(testID)
	must.NoError(t, err)
	must.SliceEmpty(t, all)
	must.NoError(t, r.remove(testID, "main"))

	first := &record{ID: testID, Card: "main", Network: "/run/netns/a", Where: place{Boot: "b", Cookie: 1<<64 - 1},
		Before: map[string]string{"ipv4/ip_forward": "0"}}
	must.NoError(t, r.write(first))
	second := &record{ID: testID, Card: "storage", Network: "/run/netns/a", Before: map[string]string{}}
	must.NoError(t, r.write(second))
	other := &record{ID: testID + "2", Card: "main", Before: map[string]string{}}
	must.NoError(t, r.write(other))

	// Another agent finds them.
	r = records{r.dir}
	every, damaged, err := r.list()
	must.NoError(t, err)
	must.SliceEmpty(t, damaged)
	must.SliceContainsAll(t, []*record{first, second, other}, every)
	got, err := r.read(testID, "main")
	must.NoError(t, err)
	must.Eq(t, first, got)
	all, damaged, err = r.all(testID)
	must.NoError(t, err)
	must.SliceEmpty(t, damaged)
	must.SliceContainsAll(t, []*record{first, second}, all)

	first.Network = "/run/netns/b"
	must.NoError(t, r.write(first))
	got, err = r.read(testID, "main")
	must.NoError(t, err)
	must.Eq(t, "/run/netns/b", got.Network)

	must.NoError(t, r.remove(testID, "main"))
	must.NoError(t, r.remove(testID, "main"))
	got, err = r.read(testID, "main")
	must.NoError(t, err)
	must.Nil(t, got)
	all, damaged, err = r.all(testID)
	must.NoError(t, err)
	must.SliceEmpty(t, damaged)
	must.Eq(t, []*record{second}, all)
	entries, err := os.ReadDir(r.dir)
	must.NoError(t, err)
	must.Len(t, 2, entries)
}

// TestRecords_Damaged: an agent that ended while it wrote leaves no half record, and
// a file that nobody can read is no reason to keep the cards of all other VMs.
func TestRecords_Damaged(t *testing.T) {
	r := records{t.TempDir()}
	must.NoError(t, r.write(&record{ID: testID, Card: "main", Network: "a", Before: map[string]string{}}))
	other := &record{ID: testID + "2", Card: "main", Before: map[string]string{}}
	must.NoError(t, r.write(other))
	must.NoError(t, os.WriteFile(r.path(testID, "main"), []byte(`{"ID":`), 0o600))
	must.NoError(t, os.WriteFile(filepath.Join(r.dir, "something else"), nil, 0o600))

	_, err := r.read(testID, "main")
	must.ErrorContains(t, err, r.path(testID, "main"))
	all, damaged, err := r.all(other.ID)
	must.NoError(t, err)
	must.Len(t, 1, damaged)
	must.Eq(t, []*record{other}, all)
	all, damaged, err = r.list()
	must.NoError(t, err)
	must.Len(t, 1, damaged)
	must.Eq(t, []*record{other}, all)

	// Files that are whole and say nothing, or something about a card with another file.
	for _, text := range []string{`null`, `{}`, `{"ID":"` + string(testID) + `"}`, `{"Card":"main"}`, `{"ID":"` + string(testID) + `3","Card":"main"}`} {
		must.NoError(t, os.WriteFile(r.path(testID, "main"), []byte(text), 0o600))
		_, err := r.read(testID, "main")
		must.ErrorContains(t, err, r.path(testID, "main")+" is damaged", must.Sprint(text))
		must.False(t, errors.Is(err, errForeign), must.Sprint(text))
		all, damaged, err := r.list()
		must.NoError(t, err)
		must.Len(t, 1, damaged, must.Sprint(text))
		must.Eq(t, []*record{other}, all, must.Sprint(text))
	}
	must.NoError(t, r.remove(testID, "main"))

	// Also not if the file has the name that fits.
	for _, rec := range []*record{{}, {ID: testID}, {Card: "main"}} {
		must.NoError(t, r.write(rec))
		all, damaged, err := r.list()
		must.NoError(t, err)
		must.Len(t, 1, damaged)
		must.Eq(t, []*record{other}, all)
		must.NoError(t, r.remove(rec.ID, rec.Card))
	}
}

// TestRecords_Foreign: the names of the devices are cut, so two cards can have the same
// ones, and so the same file.
func TestRecords_Foreign(t *testing.T) {
	first, second := func() (first, second virt.VMID) {
		seen := map[string]virt.VMID{}
		for i := 0; ; i++ {
			id := virt.VMID(fmt.Sprintf("norca-%d-vm", i))
			tap, _ := deviceNames(id, "main")
			if other, ok := seen[tap]; ok {
				return other, id
			}
			seen[tap] = id
		}
	}()
	r := records{t.TempDir()}
	must.NoError(t, r.write(&record{ID: first, Card: "main"}))
	_, err := r.read(second, "main")
	must.ErrorIs(t, err, errForeign)
	must.ErrorContains(t, err, string(first))
	all, damaged, err := r.list()
	must.NoError(t, err)
	must.SliceEmpty(t, damaged)
	must.Len(t, 1, all)
}
