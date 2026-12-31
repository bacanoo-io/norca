// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package seed

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// userDataKinds has how user data begins that cloud-init knows, a longer beginning
// before one that it contains. Capital letters do not matter. root is what the YAML
// after it has to be, and is 0 if it is not YAML, or not yet.
var userDataKinds = []struct {
	start string
	root  yaml.Kind
}{
	{"#cloud-config-archive", yaml.SequenceNode},
	{"#cloud-config-jsonp", 0},
	{"#cloud-config", yaml.MappingNode},
	{"#!", 0},
	{"#include", 0},
	{"#cloud-boothook", 0},
	{"#part-handler", 0},
	{"## template: jinja", 0},
}

// maxYAML is the most YAML that is read. In memory it takes up to a hundred times as much,
// and packed it can be tiny.
const maxYAML = 1 << 20

// yamlTurn lets one start after the other read its YAML, also when many begin together.
var yamlTurn sync.Mutex

const mimeSearch = 4096 // cloud-init looks for the header of a MIME message in so many bytes

// CheckUserData returns an error for user data that cloud-init cannot read. It would
// leave it out and report success, and the guest had no user and no key. An error says
// where the fault is, and has nothing of the text, which can have secrets.
//
// The parts of a MIME message are not checked, nor what a script or a template does.
func CheckUserData(data []byte) error {
	if bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
		var err error
		if data, err = unpack(data); err != nil {
			return err
		}
	}
	start := bytes.ToLower(bytes.TrimLeftFunc(data[:min(len(data), mimeSearch)], unicode.IsSpace))
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	for _, kind := range userDataKinds {
		if !bytes.HasPrefix(start, []byte(kind.start)) {
			continue
		}
		if kind.root == 0 {
			return nil
		}
		return checkYAML(data, kind.root)
	}
	if bytes.Contains(start, []byte("mime-version:")) {
		return nil
	}
	return errors.New(`user data: cloud-init does not know what this is: it has to begin with "#cloud-config", with "#!" for a script, or with the header of a MIME message with "MIME-Version:"`)
}

func unpack(data []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(data))
	if err == nil {
		data, err = readUpTo(r, 0, MaxFiles)
	}
	if errors.Is(err, errTooMuch) {
		return nil, fmt.Errorf("user data: unpacked it has more than %d MiB", MaxFiles>>20)
	}
	if err != nil {
		return nil, errors.New("user data: it is packed with gzip, and cannot be unpacked")
	}
	return data, nil
}

// yamlLine finds the line of a fault. The rest of such an error can have words of the
// text in it.
var yamlLine = regexp.MustCompile(`^yaml: line ([0-9]+):`)

// yamlVersion finds the line of a version. The reader here takes only 1.1, and the one
// of cloud-init each 1.x, which it reads as 1.1 too.
var yamlVersion = regexp.MustCompile(`(?m)^%YAML +1\.[0-9]+`)

// templateHint is the most likely reason of some faults.
const templateHint = `was a template such as "{{ name }}" not filled in?`

func checkYAML(data []byte, root yaml.Kind) error {
	if len(data) > maxYAML {
		return fmt.Errorf("user data: it has more than %d MiB of YAML: put large files below %s/ or %s/ of the task, and the guest gets them in %s",
			maxYAML>>20, localDir, secretsDir, GuestDir)
	}
	yamlTurn.Lock()
	defer yamlTurn.Unlock()
	data = yamlVersion.ReplaceAllLiteral(data, []byte("%YAML 1.1"))
	// A node is the text as it is. No alias is replaced, so a small text stays small.
	var doc, next yaml.Node
	d := yaml.NewDecoder(bytes.NewReader(data))
	err := d.Decode(&doc)
	if err == io.EOF {
		return nil // only comments
	}
	if err != nil {
		text := "user data: it is not valid YAML"
		if m := yamlLine.FindStringSubmatch(err.Error()); m != nil {
			text += ", near line " + m[1]
		}
		if bytes.Contains(data, []byte("{{")) {
			text += "; " + templateHint
		}
		return errors.New(text)
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != root {
		want := "a map of keys and values"
		if root == yaml.SequenceNode {
			want = "a list"
		}
		return errors.New("user data: the YAML has to be " + want)
	}
	if d.Decode(&next) != io.EOF {
		return errors.New("user data: more than one document of YAML, and cloud-init reads only one")
	}
	if err := checkNode(doc.Content[0]); err != nil {
		return fmt.Errorf("user data: %w", err)
	}
	if doc.Content[0].Tag == "!!set" {
		return errors.New("user data: the YAML has to be a map of keys and values, not a set")
	}
	return nil
}

// yamlTags has the tags that cloud-init can make a value of. For another one it drops
// all of the user data.
var yamlTags = map[yaml.Kind][]string{
	yaml.ScalarNode:   {"!!str", "!!int", "!!float", "!!bool", "!!null", "!!timestamp", "!!binary"},
	yaml.SequenceNode: {"!!seq", "!!omap", "!!pairs"},
	yaml.MappingNode:  {"!!map", "!!set"},
}

const mergeTag = "!!merge" // of the key <<

// checkNode checks that cloud-init can make values of the YAML, which is more than to
// read it. It does not look for all faults: a date that does not exist passes. An error
// has the line and nothing of what is there.
func checkNode(n *yaml.Node) error {
	if n.Kind == yaml.AliasNode {
		return nil // what it stands for is checked in its own place
	}
	if !slices.Contains(yamlTags[n.Kind], n.Tag) {
		return fmt.Errorf(`line %d: cloud-init does not know this tag, or it does not fit to the value; a text that begins with "!" or is "<<" needs quotes`, n.Line)
	}
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if err := checkEntry(n.Content[i], n.Content[i+1]); err != nil {
				return err
			}
		}
		return nil
	}
	for _, c := range n.Content {
		if err := checkNode(c); err != nil {
			return err
		}
	}
	return nil
}

func checkEntry(key, value *yaml.Node) error {
	if key.Tag == mergeTag {
		if !isMap(value) && !(target(value).Kind == yaml.SequenceNode && !slices.ContainsFunc(target(value).Content, isNoMap)) {
			return fmt.Errorf(`line %d: "<<" needs a map, or a list of maps`, key.Line)
		}
		return checkNode(value)
	}
	if target(key).Kind != yaml.ScalarNode {
		return fmt.Errorf(`line %d: a key is a map or a list, and it has to be a text; %s A text that begins with "{" or "[" needs quotes`, key.Line, templateHint)
	}
	if err := checkNode(key); err != nil {
		return err
	}
	return checkNode(value)
}

// target returns the node that an alias stands for, and another node as it is.
func target(n *yaml.Node) *yaml.Node {
	if n.Kind == yaml.AliasNode {
		return n.Alias
	}
	return n
}

func isMap(n *yaml.Node) bool   { return target(n).Kind == yaml.MappingNode }
func isNoMap(n *yaml.Node) bool { return !isMap(n) }

// metaData returns the ID of the instance and the name of the host as JSON. cloud-init reads
// it as YAML, and JSON is YAML too. Cirros reads only JSON here, and without this file it
// leaves out the whole disk and waits minutes for a server.
func metaData(c *Content) ([]byte, error) {
	if c.InstanceID == "" {
		return nil, errors.New("the instance has no ID")
	}
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(struct {
		InstanceID string `json:"instance-id"`
		Hostname   string `json:"local-hostname,omitempty"`
	}{c.InstanceID, c.Hostname})
	if err != nil {
		return nil, fmt.Errorf("the settings for cloud-init: %w", err)
	}
	return buf.Bytes(), nil
}

// cardName is what Linux takes as the name of a card, without the characters that
// other programs read in their own way.
var cardName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,14}$`)

// networkConfig returns the settings of the cards in version 2 of the format. A card is
// found by its address, so it keeps its name when the cards change places.
func networkConfig(cards []CardConfig) ([]byte, error) {
	type match struct {
		MAC string `yaml:"macaddress"`
	}
	type route struct {
		To     string `yaml:"to"`
		Via    string `yaml:"via"`
		OnLink bool   `yaml:"on-link"`
	}
	type ethernet struct {
		Match     match    `yaml:"match"`
		SetName   string   `yaml:"set-name"`
		DHCP4     bool     `yaml:"dhcp4"`
		AcceptRA  *bool    `yaml:"accept-ra,omitempty"`
		Addresses []string `yaml:"addresses,omitempty"`
		Routes    []route  `yaml:"routes,omitempty"`
		Optional  bool     `yaml:"optional,omitempty"`
	}
	ethernets, names := map[string]ethernet{}, map[string]string{}
	for _, card := range cards {
		if !cardName.MatchString(card.Name) || card.Name == "lo" {
			return nil, fmt.Errorf("%q cannot be the name of a network card in the guest", card.Name)
		}
		if _, ok := ethernets[card.Name]; ok {
			return nil, fmt.Errorf("two network cards have the name %q", card.Name)
		}
		mac, err := net.ParseMAC(card.MAC)
		if err != nil || len(mac) != 6 {
			return nil, fmt.Errorf("the network card %q has no valid MAC address", card.Name)
		}
		if other, ok := names[mac.String()]; ok {
			return nil, fmt.Errorf("the network cards %q and %q have the same MAC address", other, card.Name)
		}
		names[mac.String()] = card.Name
		e := ethernet{Match: match{mac.String()}, SetName: card.Name, DHCP4: true, Optional: !card.Primary}
		for _, address := range card.IPv6 {
			if !address.IsValid() || !address.Addr().Is6() || address.Addr().Is4In6() {
				return nil, fmt.Errorf("the network card %q has an IPv6 address that is none", card.Name)
			}
			e.Addresses = append(e.Addresses, address.String())
		}
		if len(card.IPv6) > 0 {
			e.AcceptRA = new(false) // no answer of a router reaches the guest
		}
		if via := card.IPv6Gateway; via.IsValid() {
			if len(card.IPv6) == 0 || !via.Is6() || via.Is4In6() || via.Zone() != "" {
				return nil, fmt.Errorf("the network card %q cannot have the IPv6 router %s", card.Name, via)
			}
			e.Routes = []route{{To: "::/0", Via: via.String(), OnLink: true}}
		}
		ethernets[card.Name] = e
	}
	return toYAML(struct {
		Version   int                 `yaml:"version"`
		Ethernets map[string]ethernet `yaml:"ethernets"`
	}{2, ethernets})
}

func toYAML(v any) ([]byte, error) {
	data, err := yaml.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("the settings for cloud-init: %w", err)
	}
	return data, nil
}

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// readOnlyNames are variables that bash does not let anyone set. The first one ends the
// script that reads the file, and the variables after it are lost.
var readOnlyNames = []string{"BASHOPTS", "BASH_VERSINFO", "EUID", "PPID", "SHELLOPTS", "UID"}

// longestEnv is the longest "name=value" with which Linux starts a program, without the
// zero byte at its end.
const longestEnv = 128<<10 - 1

// maxEnv is the most that all variables have together, with a "=" in each. Linux gives a
// program no more than that with the usual size of its stack.
const maxEnv = 2 << 20

// CheckEnv returns an error for an environment that is too large for a guest.
func CheckEnv(env map[string]string) error {
	size := 0
	for name, value := range env {
		if envFits(name, value) {
			size += len(name) + len("=") + len(value)
		}
	}
	if size > maxEnv {
		return fmt.Errorf("the environment of the task has more than %d MiB, and no program of the guest could be started with it", maxEnv>>20)
	}
	return nil
}

// envFits says if the file can have a variable. One that does not fit would take the others
// away: systemd refuses the whole file for a character that is none, and starts nothing with
// a variable that is too long.
func envFits(name, value string) bool {
	return envNamePattern.MatchString(name) && !slices.Contains(readOnlyNames, name) &&
		len(name)+len("=")+len(value) <= longestEnv && utf8.ValidString(value) && !strings.ContainsFunc(value, isNoCharacter)
}

// isNoCharacter is true for the zero byte, and for the numbers that Unicode never gives to a
// character.
func isNoCharacter(r rune) bool { return r == 0 || r&0xfffe == 0xfffe || r >= 0xfdd0 && r <= 0xfdef }

// The user is told so many names of variables, and so many bytes of each. A task can have
// very many, and very long ones.
const (
	mostNames   = 10
	longestName = 64
)

// LeftOut names the variables that the file of the environment cannot have, because a shell
// does not take the name, or systemd the value. It is empty if there is none. A name can
// have any characters, so each one is in quotes, and all of it is one short line of ASCII.
// If there are more than mostNames, the end says how many more.
func LeftOut(env map[string]string) string {
	var names []string
	more := 0
	for _, name := range slices.Sorted(maps.Keys(env)) {
		if envFits(name, env[name]) {
			continue
		}
		if len(names) == mostNames {
			more++
			continue
		}
		if len(name) > longestName {
			name = name[:longestName] + "..."
		}
		names = append(names, strconv.QuoteToASCII(name))
	}
	text := strings.Join(names, ", ")
	if more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	return text
}

// envFile returns the environment as a file that a shell can read with ".", and systemd
// with EnvironmentFile=. Its first line is a comment if something was left out. No name
// goes on in the next line, because all of them are in quotes, see LeftOut.
func envFile(env map[string]string) []byte {
	var buf bytes.Buffer
	if left := LeftOut(env); left != "" {
		buf.WriteString("# Norca left out: " + left + "\n")
	}
	for _, name := range slices.Sorted(maps.Keys(env)) {
		if !envFits(name, env[name]) {
			continue
		}
		// Between single quotes every character is itself, also a line break. A single
		// quote needs a piece in double quotes: the usual backslash in front of it does
		// not work in systemd.
		buf.WriteString(name + "='" + strings.ReplaceAll(env[name], "'", `'"'"'`) + "'\n")
	}
	return buf.Bytes()
}

// bootScript returns the vendor data: a script that cloud-init runs at each start of the
// guest. Keys like write_files would run only once, and cloud-init drops them when the
// user has the same ones. dir is the directory to write, and run one in memory.
//
// No name of a file or of a variable is in the script. They are only in the tar.
func bootScript(dir, run string) []byte {
	return []byte(`#cloud-boothook
#!/bin/sh
# Norca writes ` + dir + ` new at each start: env, local/ and secrets/ of the task.
set -eu
umask 077
dir='` + dir + `'
new="$dir.new"
# After a stop between the two changes of names below, only the old directory is whole.
# It comes back first, because the disk can fail.
if [ ! -e "$dir" ] && [ ! -L "$dir" ] && [ -d "$dir.old" ]; then mv "$dir.old" "$dir"; fi
disk=$(mktemp -d '` + run + `/norca-seed.XXXXXX')
trap 'umount "$disk" 2>/dev/null || :; rmdir "$disk"' EXIT
mount -t iso9660 -o ro,nodev,nosuid,noexec LABEL=` + volumeLabel + ` "$disk"
# The new directory takes the place of the old one when it is whole.
rm -rf "$new"
mkdir "$new"
tar -C "$new" -xpf - < "$disk/` + tarName + `"
chmod 0755 "$new"
rm -rf "$dir.old"
if [ -e "$dir" ] || [ -L "$dir" ]; then mv "$dir" "$dir.old"; fi
mv "$new" "$dir"
rm -rf "$dir.old"
`)
}
