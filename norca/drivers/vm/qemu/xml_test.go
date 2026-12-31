// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

var update = flag.Bool("update", false, "write the files of the golden tests")

func goldenSpec() *virt.Spec {
	return &virt.Spec{
		ID:    "norca-0a1b2c3d-0000-4000-8000-000000000001-web",
		Owner: virt.Owner{Cluster: "c0ffee00-0000-4000-8000-000000000001", NodeID: "node-1", Namespace: "default", JobID: "shop", AllocID: "0a1b2c3d-0000-4000-8000-000000000001", Task: "web", Start: "0a1b2c3d/web/1"},
		VCPUs: 2, CPU: virt.CPU{Weight: 250},
		MemoryBytes: 512 << 20, LimitBytes: 712 << 20,
		Firmware: virt.FirmwareUEFI,
		Disks: []virt.Disk{
			{Name: "root", Path: "/pool/disks/web/root.qcow2", Format: "qcow2", Base: "/pool/images/abc.qcow2"},
			{Name: "data", Path: "/pool/disks/web/data.raw", Format: "raw"},
			{Name: "seed", Path: "/run/seed/web.iso", Format: "raw", ReadOnly: true},
		},
		Cards:      []virt.Card{{Name: "default", Device: "tap0a1b2c3d", MAC: "52:54:00:12:34:56", MTU: 1400}},
		GuestAgent: true,
	}
}

func goldenFacts() *hostFacts {
	return &hostFacts{machines: []string{"pc-q35-9.0", "pc-q35-rhel9.8.0", "pc-q35-7.2"}, uefi: true, confine: "apparmor"}
}

func goldenDefinition() *definition {
	return &definition{uuid: "13131313-1313-4313-8313-131313131313", boot: "boot-1", partition: partition, console: "/run/norca/vm/0123456789abcdef"}
}

func mustXML(t *testing.T, s *virt.Spec) string {
	t.Helper()
	text, err := domainXML(s, goldenFacts(), goldenDefinition())
	must.NoError(t, err)
	return string(text)
}

func TestDomainXML_Golden(t *testing.T) {
	for name, change := range map[string]func(*virt.Spec){
		"uefi-shares": func(*virt.Spec) {},
		"bios-cores": func(s *virt.Spec) {
			s.Firmware = virt.FirmwareBIOS
			s.CPU.Dedicated, s.CPU.Shared = []int{4, 5}, []int{0, 1}
			s.Disks, s.Cards, s.GuestAgent = s.Disks[1:2], nil, false
		},
		"rhel": func(s *virt.Spec) {
			s.Options = map[string]string{"machine": "pc-q35-rhel9.8.0"}
			s.CPU.Shared = []int{0, 1, 2}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := goldenSpec()
			change(s)
			got := mustXML(t, s) + "\n"
			path := filepath.Join("testdata", name+".xml")
			if *update {
				must.NoError(t, os.WriteFile(path, []byte(got), 0o644))
			}
			must.Eq(t, strings.ReplaceAll(testFile(t, path[len("testdata/"):]), "\r\n", "\n"), got)
		})
	}
}

// TestDomainXML_Always names the rules one by one, so that a new golden file
// cannot take one away unseen.
func TestDomainXML_Always(t *testing.T) {
	s := goldenSpec()
	s.CPU.Dedicated, s.CPU.Shared = []int{4, 5}, []int{0, 1}
	got := mustXML(t, s)
	for _, exp := range []string{
		`<cpu mode="host-model">`,
		`machine="pc-q35-9.0"`,
		`<driver name="qemu" type="qcow2" cache="none" discard="unmap" error_policy="enospace">`,
		`<serial>root</serial>`,
		`<serial>data</serial>`,
		`<backend model="random">/dev/urandom</backend>`,
		`<memballoon model="virtio">`,
		`<partition>/norcavm</partition>`,
		`<hard_limit unit="b">746586112</hard_limit>`,
		`<swap_hard_limit unit="b">0</swap_hard_limit>`,
		`<on_crash>destroy</on_crash>`,
		`<suspend-to-mem enabled="no">`,
		`<suspend-to-disk enabled="no">`,
		`<target dev="tap0a1b2c3d" managed="no">`,
		`<emulatorpin cpuset="0,1">`,
		`<vcpupin vcpu="1" cpuset="5">`,
		`<shares>250</shares>`,
		`<seclabel type="dynamic" model="apparmor" relabel="yes">`,
	} {
		must.StrContains(t, got, exp)
	}
	// The label is at the base and at the seed, and at no other file.
	keep := regexp.MustCompile(`<source file="([^"]*)">\s*<seclabel model="dac" relabel="no">`)
	var files []string
	for _, m := range keep.FindAllStringSubmatch(got, -1) {
		files = append(files, m[1])
	}
	must.Eq(t, []string{"/pool/images/abc.qcow2", "/run/seed/web.iso"}, files)
	must.Eq(t, 1, strings.Count(got, "<readonly>"))
}

// TestDomainXML_Video: the boot loader of some images waits for ever without a
// screen, if BIOS starts it.
func TestDomainXML_Video(t *testing.T) {
	s := goldenSpec()
	must.StrContains(t, mustXML(t, s), `<model type="none">`)
	s.Firmware = virt.FirmwareBIOS
	must.StrContains(t, mustXML(t, s), `<model type="vga">`)
}

// TestDomainXML_Weight: libvirt takes no 1.
func TestDomainXML_Weight(t *testing.T) {
	for weight, exp := range map[uint64]string{1: "2", 2: "2", 3: "3", 10000: "10000"} {
		s := goldenSpec()
		s.CPU.Weight = weight
		must.StrContains(t, mustXML(t, s), "<shares>"+exp+"</shares>")
	}
}

func TestDomainXML_Never(t *testing.T) {
	got := mustXML(t, goldenSpec())
	for _, never := range []string{"shareable", "filesystem", "hostdev", "commandline", "host-passthrough", "graphics", "listen", `machine="q35"`, `model="selinux"`} {
		must.StrNotContains(t, got, never)
	}
}

func TestDomainXML_Escapes(t *testing.T) {
	s := goldenSpec()
	s.Owner.JobID = "</name><x a=\"1\">&amp;\x01\x00]]>é"
	s.Owner.Namespace = "\xff"
	got := mustXML(t, s)
	must.StrNotContains(t, got, "<x")
	must.Eq(t, 1, strings.Count(got, "</name>"))

	element := got[strings.Index(got, "<vm "):strings.Index(got, "</metadata>")]
	meta, err := readMetadata(element)
	must.NoError(t, err)
	must.Eq(t, s.Owner.JobID, meta.Owner.JobID)
	must.Eq(t, "boot-1", meta.Boot)

	// A path is a value too.
	s = goldenSpec()
	s.Disks[0].Path = `/pool/"><shareable/>`
	must.StrNotContains(t, mustXML(t, s), "<shareable")
}

func TestDomainXML_Refuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*virt.Spec)
		exp    string
	}{
		"no vCPU":            {func(s *virt.Spec) { s.VCPUs = 0 }, "at least one vCPU"},
		"no memory":          {func(s *virt.Spec) { s.MemoryBytes = 0 }, "does not fit"},
		"limit too small":    {func(s *virt.Spec) { s.LimitBytes = s.MemoryBytes - 1 }, "does not fit"},
		"no disk":            {func(s *virt.Spec) { s.Disks = nil }, "needs a disk"},
		"27 disks":           {func(s *virt.Spec) { s.Disks = manyDisks(27) }, "at most 26"},
		"two equal names":    {func(s *virt.Spec) { s.Disks[1].Name = "root" }, "two disks"},
		"long name":          {func(s *virt.Spec) { s.Disks[1].Name = strings.Repeat("a", 21) }, "at most 20"},
		"no path":            {func(s *virt.Spec) { s.Disks[1].Path = "" }, "no path"},
		"other format":       {func(s *virt.Spec) { s.Disks[1].Format = "vmdk" }, "only qcow2 and raw"},
		"raw with a base":    {func(s *virt.Spec) { s.Disks[1].Base = "/x" }, "only a qcow2 disk"},
		"type of no version": {func(s *virt.Spec) { s.Options = map[string]string{"machine": "q35"} }, "machine type"},
		"unknown option":     {func(s *virt.Spec) { s.Options = map[string]string{"args": "-x"} }, "no option"},
		"unknown firmware":   {func(s *virt.Spec) { s.Firmware = "x" }, "no firmware"},
		"weight 0":           {func(s *virt.Spec) { s.CPU.Weight = 0 }, "weight"},
		"one core for two":   {func(s *virt.Spec) { s.CPU.Dedicated = []int{1} }, "cores of its own"},
		"negative core":      {func(s *virt.Spec) { s.CPU.Shared = []int{-1} }, "no core"},
		"card without a tap": {func(s *virt.Spec) { s.Cards[0].Device = "" }, "no device"},
		"card without a MAC": {func(s *virt.Spec) { s.Cards[0].MAC = "" }, "no MAC"},
	} {
		t.Run(name, func(t *testing.T) {
			s := goldenSpec()
			tc.change(s)
			_, err := domainXML(s, goldenFacts(), goldenDefinition())
			must.ErrorContains(t, err, tc.exp)
		})
	}

	def := goldenDefinition()
	def.console = "/" + strings.Repeat("a", maxSocketPath)
	_, err := domainXML(goldenSpec(), goldenFacts(), def)
	must.ErrorContains(t, err, "shorter directory")

	facts := goldenFacts()
	facts.uefi = false
	_, err = domainXML(goldenSpec(), facts, goldenDefinition())
	must.ErrorContains(t, err, "OVMF")
}

func manyDisks(n int) []virt.Disk {
	disks := make([]virt.Disk, n)
	for i := range disks {
		disks[i] = virt.Disk{Name: strings.Repeat("d", i%20+1) + string(rune('a'+i%26)), Path: "/x", Format: "raw"}
		disks[i].Name = disks[i].Name[max(0, len(disks[i].Name)-20):]
	}
	return disks
}
