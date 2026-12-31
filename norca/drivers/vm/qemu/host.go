// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"cmp"
	"encoding/xml"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	golibvirt "github.com/digitalocean/go-libvirt"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

const (
	hostArch = "x86_64"
	// oldestLibvirt is 8.0, as libvirt writes it.
	oldestLibvirt = 8_000_000
)

// hostFacts is what this host can do.
type hostFacts struct {
	libvirt, qemu string
	machines      []string // types with a number, the newest first
	uefi          bool
	user, group   int    // of QEMU, -1 if libvirt does not say it
	confine       string // "apparmor" or "selinux", or empty if the host has neither
	problem       string // why no VM may start here, or empty
}

// hostAnswers is what libvirt says about the host.
type hostAnswers struct {
	libvirt, qemu uint64
	capabilities  string // XML
	domains       string // XML, empty if libvirt has no KVM here
}

func askHost(l *golibvirt.Libvirt) (*hostAnswers, error) {
	a := &hostAnswers{}
	var err error
	if a.libvirt, err = l.ConnectGetLibVersion(); err != nil {
		return nil, err
	}
	if a.capabilities, err = l.ConnectGetCapabilities(); err != nil {
		return nil, err
	}
	// The next two are errors if there is no QEMU, or no KVM for it.
	if a.qemu, err = l.ConnectGetVersion(); err != nil && !isAnswer(err) {
		return nil, err
	}
	text := func(s string) golibvirt.OptString { return golibvirt.OptString{s} }
	if a.domains, err = l.ConnectGetDomainCapabilities(nil, text(hostArch), text("q35"), text("kvm"), 0); err != nil && !isAnswer(err) {
		return nil, err
	}
	return a, nil
}

type (
	capabilitiesDoc struct {
		Host struct {
			CPU struct {
				Arch string `xml:"arch"`
			} `xml:"cpu"`
			Security []struct {
				Model  string `xml:"model"`
				Labels []struct {
					Type  string `xml:"type,attr"`
					Value string `xml:",chardata"`
				} `xml:"baselabel"`
			} `xml:"secmodel"`
		} `xml:"host"`
		Guests []struct {
			Arch struct {
				Name     string   `xml:"name,attr"`
				Machines []string `xml:"machine"`
				Domains  []struct {
					Type     string   `xml:"type,attr"`
					Machines []string `xml:"machine"`
				} `xml:"domain"`
			} `xml:"arch"`
		} `xml:"guest"`
	}
	domainCapabilitiesDoc struct {
		OS struct {
			Enums []struct {
				Name   string   `xml:"name,attr"`
				Values []string `xml:"value"`
			} `xml:"enum"`
		} `xml:"os"`
	}
)

// readHost puts together what libvirt and the files of the host say.
func readHost(a *hostAnswers, sys system) (*hostFacts, error) {
	var caps capabilitiesDoc
	if err := xml.Unmarshal([]byte(a.capabilities), &caps); err != nil {
		return nil, fmt.Errorf("reading the capabilities of the host: %w", err)
	}
	h := &hostFacts{libvirt: versionText(a.libvirt), qemu: versionText(a.qemu), user: -1, group: -1}
	if a.domains != "" {
		var doc domainCapabilitiesDoc
		if err := xml.Unmarshal([]byte(a.domains), &doc); err != nil {
			return nil, fmt.Errorf("reading what a domain can have: %w", err)
		}
		for _, enum := range doc.OS.Enums {
			h.uefi = h.uefi || enum.Name == "firmware" && slices.Contains(enum.Values, "efi")
		}
	}
	for _, guest := range caps.Guests {
		if guest.Arch.Name == hostArch {
			h.machines = append(h.machines, guest.Arch.Machines...)
			for _, d := range guest.Arch.Domains {
				if d.Type == "kvm" {
					h.machines = append(h.machines, d.Machines...)
				}
			}
		}
	}
	h.machines = numbered(h.machines)
	security := map[string]bool{}
	for _, model := range caps.Host.Security {
		security[model.Model] = true
		for _, label := range model.Labels {
			if model.Model == "dac" && label.Type == "kvm" {
				h.user, h.group = readOwner(label.Value)
			}
		}
	}
	for _, model := range []string{"apparmor", "selinux"} {
		if security[model] {
			h.confine = model
		}
	}
	h.problem = hostProblem(a, caps.Host.CPU.Arch, h, security, sys)
	return h, nil
}

// hostProblem returns the first reason why no VM may start here, with what to do.
func hostProblem(a *hostAnswers, arch string, h *hostFacts, security map[string]bool, sys system) string {
	switch {
	case arch != hostArch:
		return fmt.Sprintf("VMs need a host with the processor architecture %s, and this one has %q", hostArch, arch)
	case a.libvirt < oldestLibvirt:
		return fmt.Sprintf("libvirt %s is too old: install version 8.0 or newer", h.libvirt)
	case !sys.has("/dev/kvm"):
		return "/dev/kvm is missing: turn on virtualization in the firmware of the host and load the kernel module kvm_intel or kvm_amd"
	case !sys.has("/sys/fs/cgroup/cgroup.controllers"):
		return "the host does not use version 2 of the control groups alone: start it with systemd.unified_cgroup_hierarchy=1"
	case a.domains == "" || len(h.machines) == 0:
		return "libvirt finds no QEMU that can use KVM: install the package of QEMU for x86_64 and restart the daemon of libvirt"
	case h.user < 0:
		return "libvirt does not say which user runs QEMU: remove security_default_confined and security_driver from /etc/libvirt/qemu.conf and restart its daemon"
	case h.user == 0 || h.group == 0:
		return `QEMU runs as root or with the group root, so a guest that breaks out of its VM owns the host: set user and group in /etc/libvirt/qemu.conf to those of the package, "libvirt-qemu" on Debian and "qemu" on Red Hat and Alpine, and restart the daemon of libvirt`
	case sys.read("/sys/module/apparmor/parameters/enabled") == "Y" && !security["apparmor"]:
		return "AppArmor is on, but libvirt does not use it for its VMs: remove security_driver from /etc/libvirt/qemu.conf and restart the daemon of libvirt"
	case sys.has("/sys/fs/selinux/enforce") && !security["selinux"]:
		return "SELinux is on, but libvirt does not use it for its VMs: remove security_driver from /etc/libvirt/qemu.conf and restart the daemon of libvirt"
	case sys.startsGuests():
		return "the service libvirt-guests is on and can start old VMs together with the host: turn it off with the command 'systemctl disable --now libvirt-guests', or 'rc-update del libvirt-guests' without systemd"
	}
	return ""
}

// startsGuests says if the service is on that starts the VMs of the last run.
func (s system) startsGuests() bool {
	for _, pattern := range []string{"/etc/systemd/system/*.wants/libvirt-guests.service", "/etc/runlevels/*/libvirt-guests"} {
		if found, _ := filepath.Glob(s.path(pattern)); len(found) > 0 {
			return true
		}
	}
	return false
}

var machineType = regexp.MustCompile(`^pc-q35-(?:rhel)?([0-9]+(?:\.[0-9]+)+)$`)

// numbered returns the machine types that mean the same on each host, the newest
// first. A name without a number becomes another type with the next version.
func numbered(machines []string) []string {
	version := func(name string) []int {
		var numbers []int
		for part := range strings.SplitSeq(machineType.FindStringSubmatch(name)[1], ".") {
			n, _ := strconv.Atoi(part)
			numbers = append(numbers, n)
		}
		return numbers
	}
	kept := slices.DeleteFunc(slices.Clone(machines), func(name string) bool { return !machineType.MatchString(name) })
	slices.SortFunc(kept, func(a, b string) int {
		return cmp.Or(slices.Compare(version(b), version(a)), cmp.Compare(a, b))
	})
	return slices.Compact(kept)
}

// readOwner reads "+107:+107".
func readOwner(label string) (user, group int) {
	u, g, _ := strings.Cut(strings.TrimSpace(label), ":")
	user, err := strconv.Atoi(strings.TrimPrefix(u, "+"))
	if err != nil {
		return -1, -1
	}
	if group, err = strconv.Atoi(strings.TrimPrefix(g, "+")); err != nil {
		return user, -1
	}
	return user, group
}

func versionText(v uint64) string {
	if v == 0 {
		return ""
	}
	return fmt.Sprintf("%d.%d.%d", v/1_000_000, v/1000%1000, v%1000)
}

// publish says the facts in the words of virt. The servers place a VM by these
// attributes.
func (h *hostFacts) publish() *virt.Capabilities {
	c := &virt.Capabilities{
		Version: h.qemu,
		Healthy: h.problem == "",
		Problem: h.problem,
		Attributes: map[string]string{
			"hypervisor." + name: "1",
			"qemu.version":       h.qemu,
			"libvirt.version":    h.libvirt,
		},
		Features: map[virt.Feature]bool{
			virt.FeatureConsole:    true,
			virt.FeatureGuestAgent: true,
			virt.FeatureUEFI:       h.uefi,
		},
		Options: map[string][]string{"machine": h.machines},
	}
	if h.uefi {
		c.Attributes["firmware.uefi"] = "1"
	}
	for _, machine := range h.machines {
		c.Attributes["qemu.machine."+machine] = "1"
	}
	return c
}
