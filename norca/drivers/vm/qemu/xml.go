// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

const (
	// metadataSpace names the element of Norca in the definition of a domain.
	metadataSpace = "https://norca.io/vm/1"

	// partition is the control group of all VMs. It is at the top: below the slice
	// of the agent, systemd would take the limits of the other tasks away.
	partition = "/norcavm"

	// maxSocketPath is the longest path that Linux takes for a socket.
	maxSocketPath = 107
	// maxSerial is how much of the name of a disk the guest sees.
	maxSerial = 20

	agentChannel = "org.qemu.guest_agent.0"
)

var diskName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// metadata is what Norca keeps in the definition. It outlives a restart of the
// host. The boot ID is that of the time when the VM was defined.
type metadata struct {
	Owner virt.Owner
	Boot  string
}

// definition is what domainXML needs beside the VM and the host.
type definition struct {
	uuid      string
	boot      string
	partition string
	console   string // the socket of the serial port
}

// The types of the XML hold only what Norca writes. A text of a job is a value
// in them, so it can never become an element.
type (
	domainDoc struct {
		XMLName   xml.Name `xml:"domain"`
		Type      string   `xml:"type,attr"`
		Name      string   `xml:"name"`
		UUID      string   `xml:"uuid"`
		Metadata  metaDoc  `xml:"metadata"`
		Memory    bytesDoc `xml:"memory"`
		HardLimit bytesDoc `xml:"memtune>hard_limit"`
		SwapLimit bytesDoc `xml:"memtune>swap_hard_limit"`
		VCPU      vcpuDoc  `xml:"vcpu"`
		CPUTune   tuneDoc  `xml:"cputune"`
		Partition string   `xml:"resource>partition"`
		OS        osDoc    `xml:"os"`
		ACPI      struct{} `xml:"features>acpi"`
		APIC      struct{} `xml:"features>apic"`
		CPU       modeDoc  `xml:"cpu"`
		Clock     clockDoc `xml:"clock"`

		OnPowerOff string `xml:"on_poweroff"`
		OnReboot   string `xml:"on_reboot"`
		OnCrash    string `xml:"on_crash"`

		SuspendToMem  enabledDoc `xml:"pm>suspend-to-mem"`
		SuspendToDisk enabledDoc `xml:"pm>suspend-to-disk"`

		Devices devicesDoc  `xml:"devices"`
		Confine *confineDoc `xml:"seclabel"`
	}
	confineDoc struct {
		Type    string `xml:"type,attr"`
		Model   string `xml:"model,attr"`
		Relabel string `xml:"relabel,attr"`
	}
	metaDoc struct {
		VM struct {
			XMLName xml.Name
			Text    string `xml:",chardata"`
		}
	}
	bytesDoc struct {
		Unit  string `xml:"unit,attr"`
		Value int64  `xml:",chardata"`
	}
	vcpuDoc struct {
		Placement string `xml:"placement,attr"`
		Value     int    `xml:",chardata"`
	}
	tuneDoc struct {
		Shares      uint64   `xml:"shares"`
		VCPUPin     []pinDoc `xml:"vcpupin"`
		EmulatorPin *pinDoc  `xml:"emulatorpin"`
	}
	pinDoc struct {
		VCPU string `xml:"vcpu,attr,omitempty"`
		Set  string `xml:"cpuset,attr"`
	}
	osDoc struct {
		Firmware string       `xml:"firmware,attr,omitempty"`
		Type     osTypeDoc    `xml:"type"`
		Features *firmwareDoc `xml:"firmware"`
	}
	osTypeDoc struct {
		Arch    string `xml:"arch,attr"`
		Machine string `xml:"machine,attr"`
		Value   string `xml:",chardata"`
	}
	firmwareDoc struct {
		Feature struct {
			Enabled string `xml:"enabled,attr"`
			Name    string `xml:"name,attr"`
		} `xml:"feature"`
	}
	modeDoc struct {
		Mode string `xml:"mode,attr"`
	}
	clockDoc struct {
		Offset string `xml:"offset,attr"`
	}
	enabledDoc struct {
		Enabled string `xml:"enabled,attr"`
	}

	devicesDoc struct {
		Disks       []diskDoc    `xml:"disk"`
		Controllers []modelDoc   `xml:"controller"`
		Cards       []cardDoc    `xml:"interface"`
		Serial      charDoc      `xml:"serial"`
		Channels    []charDoc    `xml:"channel"`
		Video       videoDoc     `xml:"video"`
		Balloon     balloonDoc   `xml:"memballoon"`
		RNG         rngDoc       `xml:"rng"`
		Panic       panicModeDoc `xml:"panic"`
	}
	diskDoc struct {
		Type    string        `xml:"type,attr"`
		Device  string        `xml:"device,attr"`
		Driver  diskDriverDoc `xml:"driver"`
		Source  sourceDoc     `xml:"source"`
		Backing *backingDoc   `xml:"backingStore"`
		Target  targetDoc     `xml:"target"`
		Only    *struct{}     `xml:"readonly"`
		Serial  string        `xml:"serial"`
		Boot    *bootDoc      `xml:"boot"`
	}
	diskDriverDoc struct {
		Name        string `xml:"name,attr"`
		Type        string `xml:"type,attr"`
		Cache       string `xml:"cache,attr,omitempty"`
		Discard     string `xml:"discard,attr,omitempty"`
		ErrorPolicy string `xml:"error_policy,attr"`
	}
	sourceDoc struct {
		File  string    `xml:"file,attr,omitempty"`
		Dev   string    `xml:"dev,attr,omitempty"`
		Label *labelDoc `xml:"seclabel"`
	}
	labelDoc struct {
		Model   string `xml:"model,attr"`
		Relabel string `xml:"relabel,attr"`
	}
	// backingDoc without a type is the end of the chain. libvirt then does not
	// look into the file for more.
	backingDoc struct {
		Type    string      `xml:"type,attr,omitempty"`
		Format  *formatDoc  `xml:"format"`
		Source  *sourceDoc  `xml:"source"`
		Backing *backingDoc `xml:"backingStore"`
	}
	formatDoc struct {
		Type string `xml:"type,attr"`
	}
	targetDoc struct {
		Dev string `xml:"dev,attr"`
		Bus string `xml:"bus,attr"`
	}
	bootDoc struct {
		Order int `xml:"order,attr"`
	}
	modelDoc struct {
		Type  string `xml:"type,attr,omitempty"`
		Model string `xml:"model,attr"`
	}
	cardDoc struct {
		Type string `xml:"type,attr"`
		MAC  struct {
			Address string `xml:"address,attr"`
		} `xml:"mac"`
		Target struct {
			Dev     string `xml:"dev,attr"`
			Managed string `xml:"managed,attr"`
		} `xml:"target"`
		Model modelTypeDoc `xml:"model"`
		MTU   *mtuDoc      `xml:"mtu"`
	}
	modelTypeDoc struct {
		Type string `xml:"type,attr"`
	}
	mtuDoc struct {
		Size int `xml:"size,attr"`
	}
	charDoc struct {
		Type   string         `xml:"type,attr"`
		Source *charSourceDoc `xml:"source"`
		Target charTargetDoc  `xml:"target"`
	}
	charSourceDoc struct {
		Mode string `xml:"mode,attr"`
		Path string `xml:"path,attr"`
	}
	charTargetDoc struct {
		Type string `xml:"type,attr,omitempty"`
		Name string `xml:"name,attr,omitempty"`
		Port string `xml:"port,attr,omitempty"`
	}
	videoDoc struct {
		Model modelTypeDoc `xml:"model"`
	}
	balloonDoc struct {
		Model string `xml:"model,attr"`
		Stats struct {
			Period int `xml:"period,attr"`
		} `xml:"stats"`
	}
	rngDoc struct {
		Model   string `xml:"model,attr"`
		Backend struct {
			Model string `xml:"model,attr"`
			Path  string `xml:",chardata"`
		} `xml:"backend"`
	}
	panicModeDoc struct {
		Model string `xml:"model,attr"`
	}
)

// domainXML writes the definition of a VM. It refuses what this host or QEMU
// cannot do. The paths, sizes and IDs of a VM are in it, and nothing secret.
func domainXML(s *virt.Spec, h *hostFacts, def *definition) ([]byte, error) {
	machine := s.Options["machine"]
	switch {
	case s.VCPUs < 1:
		return nil, errors.New("a VM needs at least one vCPU")
	case s.MemoryBytes <= 0 || s.LimitBytes < s.MemoryBytes:
		return nil, fmt.Errorf("a guest with %d bytes of memory does not fit into a limit of %d", s.MemoryBytes, s.LimitBytes)
	case len(s.Disks) == 0:
		return nil, errors.New("a VM needs a disk to start from")
	case len(def.console) > maxSocketPath:
		return nil, fmt.Errorf("the path of the console has %d characters, and a socket can have %d: choose a shorter directory", len(def.console), maxSocketPath)
	case machine == "" && len(h.machines) == 0:
		return nil, errors.New("QEMU has no machine type with a number on this host")
	case machine == "":
		machine = h.machines[0]
	case !slices.Contains(h.machines, machine):
		return nil, fmt.Errorf("QEMU does not have the machine type %q on this host", machine)
	}
	for key := range s.Options {
		if key != "machine" {
			return nil, fmt.Errorf("QEMU has no option %q", key)
		}
	}
	tune, err := cpuTune(s)
	if err != nil {
		return nil, err
	}

	// JSON keeps each character of the names, also those that XML does not have.
	owner, err := json.Marshal(metadata{Owner: s.Owner, Boot: def.boot})
	if err != nil {
		return nil, err
	}
	d := &domainDoc{
		Type: "kvm", Name: string(s.ID), UUID: def.uuid,
		Memory: inBytes(s.MemoryBytes), HardLimit: inBytes(s.LimitBytes), SwapLimit: inBytes(0),
		VCPU:      vcpuDoc{Placement: "static", Value: s.VCPUs},
		CPUTune:   *tune,
		Partition: def.partition,
		OS:        osDoc{Type: osTypeDoc{Arch: hostArch, Machine: machine, Value: "hvm"}},
		// Not host-passthrough: small guests with UEFI do not start with it, and a
		// guest could move without a word to a host that lacks its features.
		CPU:        modeDoc{Mode: "host-model"},
		Clock:      clockDoc{Offset: "utc"},
		OnPowerOff: "destroy", OnReboot: "restart", OnCrash: "destroy",
		SuspendToMem: enabledDoc{"no"}, SuspendToDisk: enabledDoc{"no"},
	}
	d.Metadata.VM.XMLName = xml.Name{Space: metadataSpace, Local: "vm"}
	d.Metadata.VM.Text = string(owner)
	if h.confine != "" {
		// It is the default of libvirt. But with security_default_confined = 0 in its
		// configuration a VM without this element is not confined, and libvirt does not
		// say that anywhere.
		d.Confine = &confineDoc{Type: "dynamic", Model: h.confine, Relabel: "yes"}
	}

	switch s.Firmware {
	case virt.FirmwareBIOS:
	case virt.FirmwareUEFI:
		if !h.uefi {
			return nil, errors.New("libvirt has no UEFI firmware on this host: install the package of OVMF")
		}
		d.OS.Firmware = "efi"
		d.OS.Features = &firmwareDoc{}
		d.OS.Features.Feature.Enabled, d.OS.Features.Feature.Name = "no", "secure-boot"
	default:
		return nil, fmt.Errorf("QEMU has no firmware %q", s.Firmware)
	}

	dev := &d.Devices
	names := map[string]bool{}
	for i, disk := range s.Disks {
		if names[disk.Name] {
			return nil, fmt.Errorf("two disks have the name %q", disk.Name)
		}
		names[disk.Name] = true
		doc, err := diskXML(i, disk)
		if err != nil {
			return nil, err
		}
		dev.Disks = append(dev.Disks, *doc)
	}
	dev.Controllers = []modelDoc{{Type: "usb", Model: "none"}}
	for _, card := range s.Cards {
		if card.Device == "" || card.MAC == "" {
			return nil, fmt.Errorf("the card %q has no device or no MAC address", card.Name)
		}
		doc := cardDoc{Type: "ethernet", Model: modelTypeDoc{"virtio"}}
		doc.MAC.Address = card.MAC
		// The network of the host made the device, and takes it away.
		doc.Target.Dev, doc.Target.Managed = card.Device, "no"
		if card.MTU > 0 {
			doc.MTU = &mtuDoc{card.MTU}
		}
		dev.Cards = append(dev.Cards, doc)
	}
	dev.Serial = charDoc{Type: "unix", Source: &charSourceDoc{Mode: "bind", Path: def.console}, Target: charTargetDoc{Port: "0"}}
	if s.GuestAgent {
		dev.Channels = []charDoc{{Type: "unix", Target: charTargetDoc{Type: "virtio", Name: agentChannel}}}
	}
	dev.Video.Model.Type = "none"
	if s.Firmware == virt.FirmwareBIOS {
		// Nobody sees it. But without a screen the boot loader of the images of the
		// Red Hat family waits for ever, before the kernel of the guest starts.
		dev.Video.Model.Type = "vga"
	}
	// Only to read how much memory the guest uses.
	dev.Balloon.Model, dev.Balloon.Stats.Period = "virtio", 10
	dev.RNG.Model = "virtio"
	dev.RNG.Backend.Model, dev.RNG.Backend.Path = "random", "/dev/urandom"
	// Without it nobody learns that the kernel of the guest crashed.
	dev.Panic.Model = "isa"

	return xml.MarshalIndent(d, "", "  ")
}

func inBytes(n int64) bytesDoc { return bytesDoc{Unit: "b", Value: n} }

func diskXML(i int, disk virt.Disk) (*diskDoc, error) {
	switch {
	case i >= 26:
		return nil, errors.New("a VM can have at most 26 disks")
	case len(disk.Name) > maxSerial || !diskName.MatchString(disk.Name):
		return nil, fmt.Errorf("the name of a disk must have at most %d letters, digits, dots, dashes and underscores, not %q", maxSerial, disk.Name)
	case disk.Path == "":
		return nil, fmt.Errorf("the disk %q has no path", disk.Name)
	case disk.Format != formatQcow2 && disk.Format != formatRaw:
		return nil, fmt.Errorf("the disk %q has the format %q, and QEMU gets only qcow2 and raw", disk.Name, disk.Format)
	case disk.Base != "" && disk.Format != formatQcow2:
		return nil, fmt.Errorf("the disk %q has a base, and only a qcow2 disk can have one", disk.Name)
	}
	doc := &diskDoc{
		Type: "file", Device: "disk",
		// With this policy the guest stands still when the host has no space, and
		// each other error goes to the guest.
		Driver:  diskDriverDoc{Name: "qemu", Type: disk.Format, ErrorPolicy: "enospace"},
		Backing: &backingDoc{},
		Target:  targetDoc{Dev: "vd" + string(rune('a'+i)), Bus: "virtio"},
		Serial:  disk.Name,
	}
	if info, err := os.Stat(disk.Path); err == nil && info.Mode()&os.ModeDevice != 0 {
		doc.Type, doc.Source.Dev = "block", disk.Path
	} else {
		doc.Source.File = disk.Path
	}
	if disk.ReadOnly {
		// The driver gives the group of QEMU the right to read it.
		doc.Only, doc.Source.Label = &struct{}{}, keepOwner()
	} else {
		doc.Driver.Cache, doc.Driver.Discard = "none", "unmap"
	}
	if disk.Base != "" {
		// Without the label libvirt gives the base to the user of QEMU, and never
		// takes it back. A guest that breaks out could then write the image of all.
		doc.Backing = &backingDoc{
			Type: "file", Format: &formatDoc{formatQcow2},
			Source:  &sourceDoc{File: disk.Base, Label: keepOwner()},
			Backing: &backingDoc{},
		}
	}
	if i == 0 {
		doc.Boot = &bootDoc{1}
	}
	return doc, nil
}

// keepOwner is only about owner and rights of a file. A label of SELinux is
// still set, because QEMU cannot read the file without it.
func keepOwner() *labelDoc { return &labelDoc{Model: "dac", Relabel: "no"} }

func cpuTune(s *virt.Spec) (*tuneDoc, error) {
	if err := checkCPU(s.CPU, s.VCPUs); err != nil {
		return nil, err
	}
	tune := &tuneDoc{Shares: shares(s.CPU.Weight)}
	shared := coreList(s.CPU.Shared)
	if shared != "" {
		tune.EmulatorPin = &pinDoc{Set: shared}
	}
	for i := range s.VCPUs {
		set := shared
		if len(s.CPU.Dedicated) > 0 {
			set = strconv.Itoa(s.CPU.Dedicated[i])
		}
		if set != "" {
			tune.VCPUPin = append(tune.VCPUPin, pinDoc{VCPU: strconv.Itoa(i), Set: set})
		}
	}
	return tune, nil
}

// shares is the weight for libvirt, which writes it unchanged into cpu.weight.
// But its smallest number is 2, as in version 1 of the control groups.
func shares(weight uint64) uint64 { return max(weight, 2) }

func checkCPU(cpu virt.CPU, vcpus int) error {
	if cpu.Weight < virt.CPUWeightMin || cpu.Weight > virt.CPUWeightMax {
		return fmt.Errorf("the CPU weight %d is not between %d and %d", cpu.Weight, virt.CPUWeightMin, virt.CPUWeightMax)
	}
	if n := len(cpu.Dedicated); n > 0 && n != vcpus {
		return fmt.Errorf("a VM with %d vCPUs cannot have %d cores of its own", vcpus, n)
	}
	for _, core := range slices.Concat(cpu.Dedicated, cpu.Shared) {
		if core < 0 {
			return fmt.Errorf("there is no core %d", core)
		}
	}
	return nil
}

func coreList(cores []int) string {
	texts := make([]string, len(cores))
	for i, core := range cores {
		texts[i] = strconv.Itoa(core)
	}
	return strings.Join(texts, ",")
}

// readMetadata reads the element that domainXML wrote.
func readMetadata(text string) (*metadata, error) {
	var doc struct {
		Text string `xml:",chardata"`
	}
	if err := xml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, err
	}
	m := &metadata{}
	if err := json.Unmarshal([]byte(doc.Text), m); err != nil {
		return nil, err
	}
	return m, nil
}
