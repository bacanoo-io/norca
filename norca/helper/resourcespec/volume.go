// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package resourcespec

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/hashicorp/hcl"
	"github.com/hashicorp/hcl/hcl/ast"
	"github.com/hashicorp/hcl/hcl/token"
)

// The file of a CSI volume, in the format norca volume register reads (HCL
// or JSON): the attributes id, name, namespace, type ("csi"), external_id,
// plugin_id, clone_id, snapshot_id, capacity_min and capacity_max (a size
// such as "10GiB"), the maps secrets, parameters and context (a block or an
// object), and the blocks capability (access_mode, attachment_mode),
// mount_options (fs_type, mount_flags) and topology_request (required and
// preferred, each with topology blocks of segments). Rigger decodes the
// volumes of a module with ParseCSIVolume. Unlike the command, it refuses an
// attribute or a block it does not know, and an attribute or a block
// written twice.

// volumeStrings are the string attributes of a volume, by the field they
// set.
var volumeStrings = map[string]func(*api.CSIVolume) *string{
	"id":          func(v *api.CSIVolume) *string { return &v.ID },
	"name":        func(v *api.CSIVolume) *string { return &v.Name },
	"namespace":   func(v *api.CSIVolume) *string { return &v.Namespace },
	"external_id": func(v *api.CSIVolume) *string { return &v.ExternalID },
	"plugin_id":   func(v *api.CSIVolume) *string { return &v.PluginID },
	"clone_id":    func(v *api.CSIVolume) *string { return &v.CloneID },
	"snapshot_id": func(v *api.CSIVolume) *string { return &v.SnapshotID },
}

// volumeMaps are the map attributes of a volume, by the field they set.
var volumeMaps = map[string]func(*api.CSIVolume) *map[string]string{
	"secrets":    func(v *api.CSIVolume) *map[string]string { return (*map[string]string)(&v.Secrets) },
	"parameters": func(v *api.CSIVolume) *map[string]string { return &v.Parameters },
	"context":    func(v *api.CSIVolume) *map[string]string { return &v.Context },
}

// ParseCSIVolume parses the file of a CSI volume. Its type must be "csi".
func ParseCSIVolume(src []byte) (*api.CSIVolume, error) {
	root, err := hcl.ParseBytes(src)
	if err != nil {
		return nil, err
	}
	list, ok := root.Node.(*ast.ObjectList)
	if !ok {
		return nil, errors.New("the volume is not an object")
	}

	vol := &api.CSIVolume{}
	var volType string
	seen := map[string]bool{}
	for _, item := range list.Items {
		key, err := itemKey(item)
		if err != nil {
			return nil, err
		}
		if seen[key] && key != "capability" {
			return nil, fmt.Errorf("%s is written twice", key)
		}
		seen[key] = true

		if field, ok := volumeStrings[key]; ok {
			if *field(vol), err = literalString(key, item.Val); err != nil {
				return nil, err
			}
			continue
		}
		if field, ok := volumeMaps[key]; ok {
			if *field(vol), err = stringMap(key, item.Val); err != nil {
				return nil, err
			}
			continue
		}
		switch key {
		case "type":
			volType, err = literalString(key, item.Val)
		case "capacity_min":
			vol.RequestedCapacityMin, err = byteSize(key, item.Val)
		case "capacity_max":
			vol.RequestedCapacityMax, err = byteSize(key, item.Val)
		case "capability":
			err = volumeCapabilities(vol, item.Val)
		case "mount_options":
			vol.MountOptions, err = mountOptions(item.Val)
		case "topology_request":
			vol.RequestedTopologies, err = topologyRequest(item.Val)
		default:
			err = fmt.Errorf("a volume has no attribute or block %s", key)
		}
		if err != nil {
			return nil, err
		}
	}

	switch {
	case volType == "":
		return nil, errors.New(`the volume has no type; a volume of a release is of the type "csi"`)
	case !strings.EqualFold(volType, "csi"):
		return nil, fmt.Errorf(`the volume is of the type %q; a volume of a release is of the type "csi"`, volType)
	}
	return vol, nil
}

// itemKey returns the one key of an item: an attribute, or a block without
// a label.
func itemKey(item *ast.ObjectItem) (string, error) {
	if len(item.Keys) == 0 {
		return "", errors.New("an item without a name")
	}
	key, ok := item.Keys[0].Token.Value().(string)
	if !ok {
		return "", fmt.Errorf("an item named %s", item.Keys[0].Token.Text)
	}
	if len(item.Keys) > 1 {
		return "", fmt.Errorf("the block %s takes no label", key)
	}
	return key, nil
}

// literalString returns the string of a literal: a string, or the text of a
// number or a bool.
func literalString(name string, node ast.Node) (string, error) {
	lit, ok := node.(*ast.LiteralType)
	if !ok {
		return "", fmt.Errorf("%s is not a string", name)
	}
	switch lit.Token.Type {
	case token.STRING, token.HEREDOC, token.IDENT:
		s, _ := lit.Token.Value().(string)
		return s, nil
	case token.NUMBER, token.FLOAT, token.BOOL:
		return lit.Token.Text, nil
	default:
		return "", fmt.Errorf("%s is not a string", name)
	}
}

// objects returns the objects of a block written once or more, or of a list
// of objects (the JSON form).
func objects(name string, node ast.Node) ([]*ast.ObjectType, error) {
	switch n := node.(type) {
	case *ast.ObjectType:
		return []*ast.ObjectType{n}, nil
	case *ast.ListType:
		out := make([]*ast.ObjectType, 0, len(n.List))
		for _, item := range n.List {
			obj, ok := item.(*ast.ObjectType)
			if !ok {
				return nil, fmt.Errorf("%s is not a block", name)
			}
			out = append(out, obj)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%s is not a block", name)
	}
}

// oneObject returns the object of a block written once.
func oneObject(name string, node ast.Node) (*ast.ObjectType, error) {
	objs, err := objects(name, node)
	if err != nil {
		return nil, err
	}
	if len(objs) != 1 {
		return nil, fmt.Errorf("%s is written once", name)
	}
	return objs[0], nil
}

// stringMap returns the map of a block or an object of string attributes.
func stringMap(name string, node ast.Node) (map[string]string, error) {
	obj, err := oneObject(name, node)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(obj.List.Items))
	return out, addStrings(out, name, obj)
}

// mergedStringMap returns the map of the blocks of string attributes with the
// name in list, or nil if there is none.
func mergedStringMap(name string, list *ast.ObjectList) (map[string]string, error) {
	var out map[string]string
	for _, item := range list.Filter(name).Items {
		if len(item.Keys) > 0 {
			return nil, fmt.Errorf("the block %s takes no label", name)
		}
		objs, err := objects(name, item.Val)
		if err != nil {
			return nil, err
		}
		if out == nil {
			out = map[string]string{}
		}
		for _, obj := range objs {
			if err := addStrings(out, name, obj); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// addStrings adds the attributes of the object with the name to out, each with
// the text that is written there.
func addStrings(out map[string]string, name string, obj *ast.ObjectType) error {
	for _, item := range obj.List.Items {
		key, err := itemKey(item)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if _, dup := out[key]; dup {
			return fmt.Errorf("%s: %s is written twice", name, key)
		}
		if out[key], err = literalString(name+"."+key, item.Val); err != nil {
			return err
		}
	}
	return nil
}

// attributes returns the string attributes of a block, refusing the names
// that are not in known.
func attributes(name string, obj *ast.ObjectType, known ...string) (map[string]ast.Node, error) {
	out := map[string]ast.Node{}
	for _, item := range obj.List.Items {
		key, err := itemKey(item)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if !contains(known, key) {
			return nil, fmt.Errorf("%s has no attribute %s", name, key)
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("%s: %s is written twice", name, key)
		}
		out[key] = item.Val
	}
	return out, nil
}

func contains(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

// volumeCapabilities appends the capabilities of capability blocks.
func volumeCapabilities(vol *api.CSIVolume, node ast.Node) error {
	objs, err := objects("capability", node)
	if err != nil {
		return err
	}
	for _, obj := range objs {
		attrs, err := attributes("capability", obj, "access_mode", "attachment_mode")
		if err != nil {
			return err
		}
		c := &api.CSIVolumeCapability{}
		if n, ok := attrs["access_mode"]; ok {
			s, err := literalString("capability.access_mode", n)
			if err != nil {
				return err
			}
			c.AccessMode = api.CSIVolumeAccessMode(s)
		}
		if n, ok := attrs["attachment_mode"]; ok {
			s, err := literalString("capability.attachment_mode", n)
			if err != nil {
				return err
			}
			c.AttachmentMode = api.CSIVolumeAttachmentMode(s)
		}
		vol.RequestedCapabilities = append(vol.RequestedCapabilities, c)
	}
	return nil
}

// mountOptions returns the mount options of a mount_options block. The
// mount group belongs in the volume block of a job.
func mountOptions(node ast.Node) (*api.CSIMountOptions, error) {
	obj, err := oneObject("mount_options", node)
	if err != nil {
		return nil, err
	}
	attrs, err := attributes("mount_options", obj, "fs_type", "mount_flags")
	if err != nil {
		return nil, err
	}
	out := &api.CSIMountOptions{}
	if n, ok := attrs["fs_type"]; ok {
		if out.FSType, err = literalString("mount_options.fs_type", n); err != nil {
			return nil, err
		}
	}
	if n, ok := attrs["mount_flags"]; ok {
		flags, ok := n.(*ast.ListType)
		if !ok {
			return nil, errors.New("mount_options.mount_flags is not a list of strings")
		}
		for _, f := range flags.List {
			s, err := literalString("mount_options.mount_flags", f)
			if err != nil {
				return nil, err
			}
			out.MountFlags = append(out.MountFlags, s)
		}
	}
	return out, nil
}

// topologyRequest returns the topologies of a topology_request block: those
// of its required and its preferred block, each a topology block with the
// segments of a topology. A topology or segments block without segments is
// left out.
func topologyRequest(node ast.Node) (*api.CSITopologyRequest, error) {
	obj, err := oneObject("topology_request", node)
	if err != nil {
		return nil, err
	}
	attrs, err := attributes("topology_request", obj, "required", "preferred")
	if err != nil {
		return nil, err
	}
	out := &api.CSITopologyRequest{}
	if n, ok := attrs["required"]; ok {
		if out.Required, err = topologies("topology_request.required", n); err != nil {
			return nil, err
		}
	}
	if n, ok := attrs["preferred"]; ok {
		if out.Preferred, err = topologies("topology_request.preferred", n); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// topologies returns the topologies of a required or preferred block.
func topologies(name string, node ast.Node) ([]*api.CSITopology, error) {
	obj, err := oneObject(name, node)
	if err != nil {
		return nil, err
	}
	var out []*api.CSITopology
	for _, item := range obj.List.Items {
		key, err := itemKey(item)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if key != "topology" {
			return nil, fmt.Errorf("%s has no attribute or block %s", name, key)
		}
		tops, err := objects(name+".topology", item.Val)
		if err != nil {
			return nil, err
		}
		for _, top := range tops {
			for _, seg := range top.List.Items {
				segKey, err := itemKey(seg)
				if err != nil {
					return nil, fmt.Errorf("%s.topology: %w", name, err)
				}
				if segKey != "segments" {
					return nil, fmt.Errorf("%s.topology has no attribute or block %s", name, segKey)
				}
				segments, err := stringMap(name+".topology.segments", seg.Val)
				if err != nil {
					return nil, err
				}
				if len(segments) > 0 {
					out = append(out, &api.CSITopology{Segments: segments})
				}
			}
		}
	}
	return out, nil
}

// byteSizes are the units of a size, by their lower case names: SI units
// (kB, MB, ...), binary units (KiB, MiB, ...), and their short forms (k,
// Ki, ...).
var byteSizes = map[string]float64{
	"": 1, "b": 1,
	"k": 1e3, "kb": 1e3, "ki": 1 << 10, "kib": 1 << 10,
	"m": 1e6, "mb": 1e6, "mi": 1 << 20, "mib": 1 << 20,
	"g": 1e9, "gb": 1e9, "gi": 1 << 30, "gib": 1 << 30,
	"t": 1e12, "tb": 1e12, "ti": 1 << 40, "tib": 1 << 40,
	"p": 1e15, "pb": 1e15, "pi": 1 << 50, "pib": 1 << 50,
	"e": 1e18, "eb": 1e18, "ei": 1 << 60, "eib": 1 << 60,
}

// byteSize returns the bytes of a size: a number of bytes, or a number and
// a unit ("10 MiB", "1G", "1.5GB"). An empty string is 0.
func byteSize(name string, node ast.Node) (int64, error) {
	text, err := literalString(name, node)
	if err != nil {
		return 0, err
	}
	n, err := ParseByteSize(text)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %w", name, err)
	}
	return n, nil
}

// thousands is a number with commas between its thousands.
var thousands = regexp.MustCompile(`^[1-9][0-9]{0,2}(,[0-9]{3})+(\.[0-9]*)?$`)

// ParseByteSize returns the bytes of a size: a number of bytes, or a number
// and a unit, in any case ("10 MiB", "1G", "1.5GB", "2,000"). An empty text
// is 0.
func ParseByteSize(text string) (int64, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, nil
	}
	end := strings.IndexFunc(text, func(r rune) bool { return !unicode.IsDigit(r) && r != '.' && r != ',' })
	if end < 0 {
		end = len(text)
	}
	number := text[:end]
	if strings.Contains(number, ",") {
		if !thousands.MatchString(number) {
			return 0, fmt.Errorf("%q is not a size: a comma separates thousands, use a point for decimals", text)
		}
		number = strings.ReplaceAll(number, ",", "")
	}
	value, err := strconv.ParseFloat(number, 64)
	if err != nil || number == "" {
		return 0, fmt.Errorf("%q is not a size", text)
	}
	unit, ok := byteSizes[strings.ToLower(strings.TrimSpace(text[end:]))]
	if !ok {
		return 0, fmt.Errorf("%q has an unknown unit", text)
	}
	bytes := value * unit
	if bytes >= math.MaxInt64 {
		return 0, fmt.Errorf("%q is too large", text)
	}
	return int64(bytes), nil
}
