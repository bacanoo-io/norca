// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

func TestHost_Refuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(f *fakeHost)
		exp    []string // the reason, and what to do
	}{
		"QEMU as root": {func(f *fakeHost) {
			f.capabilities = strings.ReplaceAll(f.capabilities, "+64055:+64055", "+0:+64055")
		}, []string{"runs as root", "set user and group", `"libvirt-qemu" on Debian`, `"qemu" on Red Hat and Alpine`}},
		"QEMU with the group of root": {func(f *fakeHost) {
			f.capabilities = strings.ReplaceAll(f.capabilities, "+64055:+64055", "+64055:+0")
		}, []string{"the group root", "set user and group"}},
		"no user": {func(f *fakeHost) {
			f.capabilities = strings.ReplaceAll(f.capabilities, "<model>dac</model>", "<model>x</model>")
		}, []string{"which user", "remove security_default_confined"}},
		"AppArmor not used": {func(f *fakeHost) {
			f.capabilities = strings.ReplaceAll(f.capabilities, "<model>apparmor</model>", "<model>none</model>")
		}, []string{"AppArmor is on", "remove security_driver"}},
		"SELinux not used": {func(f *fakeHost) { f.write("/sys/fs/selinux/enforce", "0") }, []string{"SELinux is on", "remove security_driver"}},
		"no KVM":           {func(f *fakeHost) { f.remove("/dev/kvm") }, []string{"/dev/kvm", "firmware"}},
		"cgroups v1":       {func(f *fakeHost) { f.remove("/sys/fs/cgroup/cgroup.controllers") }, []string{"version 2", "systemd.unified_cgroup_hierarchy=1"}},
		"libvirt-guests": {func(f *fakeHost) {
			f.write("/etc/systemd/system/multi-user.target.wants/libvirt-guests.service", "")
		}, []string{"libvirt-guests", "systemctl disable"}},
		"libvirt-guests without systemd": {func(f *fakeHost) { f.write("/etc/runlevels/default/libvirt-guests", "") }, []string{"libvirt-guests", "rc-update del"}},
		"old libvirt":                    {func(f *fakeHost) { f.libvirt = 7_010_000 }, []string{"7.10.0 is too old", "install version 8.0"}},
		"no QEMU for KVM":                {func(f *fakeHost) { f.features = "" }, []string{"no QEMU", "install the package"}},
		"another processor": {func(f *fakeHost) {
			f.capabilities = strings.ReplaceAll(f.capabilities, "<arch>x86_64</arch>", "<arch>aarch64</arch>")
		}, []string{"aarch64", "x86_64"}},
	} {
		t.Run(name, func(t *testing.T) {
			f, h, _ := testHypervisor(t)
			tc.change(f)
			c, err := h.Capabilities(t.Context())
			must.NoError(t, err)
			must.False(t, c.Healthy)
			for _, exp := range tc.exp {
				must.StrContains(t, c.Problem, exp)
			}
			err = h.Define(t.Context(), testSpec(t))
			must.EqError(t, err, c.Problem)
		})
	}
}

func TestHost_Capabilities(t *testing.T) {
	f, h, _ := testHypervisor(t)
	f.write("/proc/sys/fs/protected_hardlinks", "0\n") // only a warning
	c, err := h.Capabilities(t.Context())
	must.NoError(t, err)
	must.True(t, c.Healthy, must.Sprint(c.Problem))
	must.Eq(t, "7.2.22", c.Version)
	must.True(t, c.Features[virt.FeatureUEFI])
	must.Eq(t, "pc-q35-7.2", c.Options["machine"][0])
	for _, attribute := range []string{"hypervisor.qemu", "firmware.uefi", "qemu.machine.pc-q35-7.2", "qemu.machine.pc-q35-2.10"} {
		must.MapContainsKey(t, c.Attributes, attribute)
	}
	must.MapNotContainsKey(t, c.Attributes, "qemu.machine.q35")
	group, err := h.Group(t.Context())
	must.NoError(t, err)
	must.Eq(t, 64055, group)
	must.StrContains(t, defined(t, f, h), `<seclabel type="dynamic" model="apparmor" relabel="yes">`)
}

// defined returns what libvirt gets as the definition of a VM.
func defined(t *testing.T, f *fakeHost, h *Hypervisor) (text string) {
	s := testSpec(t)
	must.NoError(t, h.Define(t.Context(), s))
	f.on(string(s.ID), func(d *fakeDomain) { text = d.text })
	return text
}

// TestHost_NoConfinement: this host has neither AppArmor nor SELinux.
func TestHost_NoConfinement(t *testing.T) {
	f, h, _ := testHypervisor(t)
	f.capabilities = strings.ReplaceAll(f.capabilities, "<model>apparmor</model>", "<model>none</model>")
	f.write("/sys/module/apparmor/parameters/enabled", "N")
	must.StrNotContains(t, defined(t, f, h), `<seclabel type=`)
}

// TestHost_CapabilitiesOfRocky has SELinux in place of AppArmor, and the types
// of its own.
func TestHost_CapabilitiesOfRocky(t *testing.T) {
	f, h, _ := testHypervisor(t)
	f.capabilities, f.features = testFile(t, "capabilities-rocky.xml"), testFile(t, "domain-rocky.xml")
	f.remove("/sys/module/apparmor")
	f.write("/sys/fs/selinux/enforce", "1")
	c, err := h.Capabilities(t.Context())
	must.NoError(t, err)
	must.True(t, c.Healthy, must.Sprint(c.Problem))
	must.True(t, c.Features[virt.FeatureUEFI])
	must.Eq(t, "pc-q35-rhel9.8.0", c.Options["machine"][0])
	group, err := h.Group(t.Context())
	must.NoError(t, err)
	must.Eq(t, 107, group)
	must.StrContains(t, defined(t, f, h), `<seclabel type="dynamic" model="selinux" relabel="yes">`)
}

func TestHost_NumberedTypes(t *testing.T) {
	must.Eq(t, []string{"pc-q35-10.0", "pc-q35-rhel9.8.0", "pc-q35-7.2", "pc-q35-4.0.1", "pc-q35-4.0"},
		numbered([]string{"q35", "pc", "pc-i440fx-7.2", "pc-q35-4.0", "pc-q35-7.2", "pc-q35-10.0", "pc-q35-7.2", "pc-q35-rhel9.8.0", "pc-q35-4.0.1", "pc-q35-noble"}))
}

// TestHost_NoDaemon: the agent can start before libvirt is there. Then the reason
// is said, and all works as soon as the daemon answers.
func TestHost_NoDaemon(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "none")
	h, err := New(Config{Socket: socket, NodeID: "node", RunDir: t.TempDir()}, hclog.NewNullLogger())
	must.NoError(t, err)
	defer h.Close()
	_, err = h.Capabilities(t.Context())
	must.ErrorContains(t, err, socket)
	_, err = h.List(t.Context())
	must.ErrorContains(t, err, socket)

	f, h, _ := testHypervisor(t)
	f.stop()
	_, err = h.Capabilities(t.Context())
	must.Error(t, err)
}
