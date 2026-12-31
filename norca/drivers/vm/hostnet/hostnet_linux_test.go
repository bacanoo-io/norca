// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package hostnet

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shoenig/test/must"
)

// The tests in this file need no root.

func TestConnect_Refuses(t *testing.T) {
	good := virt.CardConfig{ID: testID, Name: "main", Mode: virt.CardTranslated, Network: "/nothing/here", Interface: "eth0",
		Addresses: []netip.Prefix{netip.MustParsePrefix("fd00::2/64"), netip.MustParsePrefix("10.98.0.2/24")}, MAC: "52:54:00:01:02:03"}
	for _, tc := range []struct {
		change func(c *virt.CardConfig)
		want   string
	}{
		{func(c *virt.CardConfig) {}, "failed to open the network"},
		{func(c *virt.CardConfig) { c.ID = "" }, "needs the ID"},
		{func(c *virt.CardConfig) { c.Name = "" }, "needs the ID"},
		{func(c *virt.CardConfig) { c.Mode = "macvtap" }, `network mode "macvtap"`},
		{func(c *virt.CardConfig) { c.Interface = "" }, "interface"},
		{func(c *virt.CardConfig) { c.Interface = "vm0" }, "interface"},
		{func(c *virt.CardConfig) { c.Interface = "vm0br" }, "interface"},
		// The MAC of the config is not the one of a guest in a network of the operator.
		{func(c *virt.CardConfig) { c.Mode, c.MAC = virt.CardDirect, "" }, "failed to open the network"},
		{func(c *virt.CardConfig) { c.Mode, c.Addresses = virt.CardDirect, nil }, "no IPv4 address"},
		{func(c *virt.CardConfig) { c.Addresses = c.Addresses[:1] }, "no IPv4 address"},
		{func(c *virt.CardConfig) { c.MAC = "" }, "MAC"},
		{func(c *virt.CardConfig) { c.MAC = "00:00:00:00:00:00" }, "MAC"},
		{func(c *virt.CardConfig) { c.MAC = "53:54:00:01:02:03" }, "MAC"},
		{func(c *virt.CardConfig) { c.MAC = "02:00:00:00:00:01" }, "MAC"},
		{func(c *virt.CardConfig) { c.MAC = "02:00:00:00:00:00:00:01" }, "MAC"},
	} {
		n := New(testlog.HCLogger(t), filepath.Join(t.TempDir(), "records"))
		c := good
		tc.change(&c)
		conn, err := n.Connect(t.Context(), &c)
		must.ErrorContains(t, err, tc.want)
		must.Nil(t, conn)
		must.DirNotExists(t, n.records.dir)
	}
	must.Error(t, New(testlog.HCLogger(t), t.TempDir()).Disconnect(t.Context(), &virt.Connection{}))
}

// TestDo: a call ends with its context, and the next one waits until the work of the
// one before is really over. What nobody waited for is undone.
func TestDo(t *testing.T) {
	n := New(testlog.HCLogger(t), t.TempDir())
	ctx, giveUp := context.WithCancel(t.Context())
	started, release := make(chan struct{}), make(chan struct{})
	var steps []string
	result := make(chan error, 1)
	go func() {
		result <- n.do(ctx, func() error {
			close(started)
			<-release
			steps = append(steps, "first")
			return nil
		}, func() { steps = append(steps, "undo") })
	}()
	<-started
	giveUp()
	must.ErrorIs(t, <-result, context.Canceled)

	must.ErrorIs(t, n.do(ctx, func() error { t.Error("called"); return nil }, nil), context.Canceled)
	waits, end := context.WithCancel(t.Context())
	go func() {
		result <- n.do(waits, func() error { t.Error("called"); return nil }, nil)
	}()
	end()
	must.ErrorIs(t, <-result, context.Canceled)

	go func() {
		result <- n.do(t.Context(), func() error {
			steps = append(steps, "second")
			return os.ErrExist
		}, func() { t.Error("a call that failed has nothing to undo") })
	}()
	close(release)
	must.ErrorIs(t, <-result, os.ErrExist)
	must.Eq(t, []string{"first", "undo", "second"}, steps)

	// Who got the answer keeps what was made.
	must.NoError(t, n.do(t.Context(), func() error { return nil }, func() { t.Error("called") }))
	must.NoError(t, n.do(t.Context(), func() error { return nil }, nil))
}

// TestCards_NoNetwork: the records of networks that are gone, and one that nobody can
// read.
func TestCards_NoNetwork(t *testing.T) {
	n := New(testlog.HCLogger(t), t.TempDir())
	cards, err := n.Cards(t.Context())
	must.NoError(t, err)
	must.SliceEmpty(t, cards)

	file := filepath.Join(t.TempDir(), "network")
	must.NoError(t, os.WriteFile(file, nil, 0o600)) // the file is there for a moment longer
	must.NoError(t, n.records.write(&record{ID: testID, Card: "main", Network: "/nothing/here"}))
	must.NoError(t, n.records.write(&record{ID: testID, Card: "storage", Network: file}))
	must.NoError(t, os.WriteFile(n.records.path(testID, "damaged"), []byte("{"), 0o600))
	// Nobody can say anything about this one, and that hides no other one.
	must.NoError(t, n.records.write(&record{ID: testID, Card: "not seen", Network: filepath.Join(file, "below")}))
	cards, err = n.Cards(t.Context())
	must.NoError(t, err)
	must.SliceContainsAll(t, []virt.KnownCard{
		{ID: testID, Name: "main", Network: "/nothing/here"},
		{ID: testID, Name: "storage", Network: file},
	}, cards)
}

// TestResume_GoneOrNotSeen: only what is certain ends a card.
func TestResume_GoneOrNotSeen(t *testing.T) {
	file := filepath.Join(t.TempDir(), "network")
	must.NoError(t, os.WriteFile(file, nil, 0o600))
	conn := &virt.Connection{Card: virt.Card{MAC: "52:54:00:01:02:03"}, Config: virt.CardConfig{ID: testID, Name: "main",
		Mode: virt.CardTranslated, Interface: "eth0", Addresses: []netip.Prefix{netip.MustParsePrefix("10.98.0.2/24")}}}
	for path, gone := range map[string]bool{"/nothing/here": true, file: true, filepath.Join(file, "below"): false} {
		conn.Config.Network = path
		err := New(testlog.HCLogger(t), t.TempDir()).Resume(t.Context(), conn)
		must.ErrorContains(t, err, "failed to open the network")
		must.Eq(t, gone, errors.Is(err, virt.ErrCardGone), must.Sprint(path))
	}
}

func TestCheck_MissingModule(t *testing.T) {
	n := New(testlog.HCLogger(t), t.TempDir())
	n.proc, n.sys, n.lib = t.TempDir(), t.TempDir(), t.TempDir()
	write := func(path, text string) {
		must.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		must.NoError(t, os.WriteFile(path, []byte(text), 0o644))
	}
	write(filepath.Join(n.proc, "sys/kernel/osrelease"), "6.1.0-test\n")
	list := func(leaveOut string) {
		var text strings.Builder
		for _, name := range slices.Concat(neededModules, directModules) {
			if name != leaveOut {
				text.WriteString("kernel/net/" + name + ".ko.xz:\n")
			}
		}
		write(filepath.Join(n.lib, "6.1.0-test/modules.dep"), text.String())
	}
	for _, name := range neededModules {
		list(name)
		features, err := n.Check(t.Context())
		must.ErrorContains(t, err, ": "+name)
		must.MapEmpty(t, features)
	}

	// With all of them it is another part of the host that decides.
	for _, name := range append([]string{""}, directModules...) {
		list(name)
		if features, err := n.Check(t.Context()); err == nil {
			must.Eq(t, map[string]bool{"bridge": true, "cni": name == ""}, features)
		} else {
			must.StrNotContains(t, err.Error(), "modules")
		}
	}
}
