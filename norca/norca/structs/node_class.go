// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"strings"

	"github.com/mitchellh/hashstructure"
)

const (
	// NodeUniqueNamespace is a prefix that can be appended to node meta or
	// attribute keys to mark them for exclusion in computed node class.
	NodeUniqueNamespace = "unique."
)

// NodeValueScope says which nodes have the same value of an attribute or a meta key.
type NodeValueScope int

const (
	// NodeValueOfClass is the same for all nodes of a computed class.
	NodeValueOfClass NodeValueScope = iota

	// NodeValueMeasured is a number that a client measures. It can differ a little
	// between equal machines, and between two starts of the same one.
	NodeValueMeasured

	// NodeValueOfMachine is given by node scaling to each machine that it makes.
	NodeValueOfMachine

	// NodeValueUnique has a key of the unique namespace, or is a name of a node. The key says
	// that nodes of one class can differ in it, not that each node has another value: the
	// version of the cgroups is there too.
	NodeValueUnique

	// NodeValueName is a name, an ID or an address of a node, which no other node has.
	NodeValueName
)

// outsideClass has the attributes and the meta keys that are not part of the computed class,
// beside those of the unique namespace. With one of them in the hash equal machines would be
// of different classes. A constraint on one of them escapes the class. Both rules read this
// list, with scopeOfKey: a value that is not in the hash and does not escape gives the
// answer of one node for others that differ in it.
var outsideClass = map[string]NodeValueScope{
	"attr." + NodeAttrAdvertiseAddress:    NodeValueName,
	"attr." + NodeAttrAllocMigrateAddress: NodeValueName,

	"attr.memory.totalbytes":        NodeValueMeasured,
	"attr.cpu.totalcompute":         NodeValueMeasured,
	"attr.cpu.frequency":            NodeValueMeasured,
	"attr.cpu.frequency.power":      NodeValueMeasured,
	"attr.cpu.frequency.efficiency": NodeValueMeasured,

	"meta." + NodeMetaInstance:    NodeValueOfMachine,
	"meta." + NodeMetaRequest:     NodeValueOfMachine,
	"meta." + NodeMetaCreatedAt:   NodeValueOfMachine,
	"meta." + NodeMetaCertExpires: NodeValueOfMachine,
}

// scopeOfKey returns the scope of a value of a node by its name in a target, such as
// "attr.kernel.name".
func scopeOfKey(key string) NodeValueScope {
	for _, prefix := range []string{"node.", "attr.", "meta."} {
		if name, ok := strings.CutPrefix(key, prefix); ok && IsUniqueNamespace(name) {
			if isNameOfNode(key) {
				return NodeValueName
			}
			return NodeValueUnique
		}
	}
	return outsideClass[key]
}

// isNameOfNode returns whether the value with this key of the unique namespace is a name, an ID or
// an address of a node.
func isNameOfNode(key string) bool {
	switch key {
	case "node.unique.id", "node.unique.name", "attr.unique.hostname", "attr.unique.network.ip-address", "attr.unique.consul.name":
		return true
	}
	// A cloud gives names, IDs and addresses there, but the tags and the metadata are those that
	// the user gave to the machine, or to many of them.
	name, ok := strings.CutPrefix(key, "attr.unique.platform.")
	return ok && !strings.Contains(name, ".tag.") && !strings.Contains(name, ".attr.")
}

// TargetScope returns the scope of the value of a node that the target of a constraint
// names, the widest one if it names several. A literal is NodeValueOfClass.
func TargetScope(target string) NodeValueScope {
	scope := NodeValueOfClass
	for _, part := range strings.Split(target, "${")[1:] {
		key, _, _ := strings.Cut(part, "}")
		scope = max(scope, scopeOfKey(key))
	}
	return scope
}

// UniqueNamespace takes a key and returns the key marked under the unique
// namespace.
func UniqueNamespace(key string) string {
	return fmt.Sprintf("%s%s", NodeUniqueNamespace, key)
}

// IsUniqueNamespace returns whether the key is under the unique namespace.
func IsUniqueNamespace(key string) bool {
	return strings.HasPrefix(key, NodeUniqueNamespace)
}

// ComputeClass computes a derived class for the node based on its attributes.
// ComputedClass is a unique id that identifies nodes with a common set of
// attributes and capabilities. Thus, when calculating a node's computed class
// we avoid including any uniquely identifying fields.
func (n *Node) ComputeClass() error {
	hash, err := hashstructure.Hash(n, nil)
	if err != nil {
		return err
	}

	n.ComputedClass = fmt.Sprintf("v1:%d", hash)
	return nil
}

// HashInclude is used to denylist uniquely identifying node fields from being
// included in the computed node class.
func (n Node) HashInclude(field string, v interface{}) (bool, error) {
	switch field {
	case "Datacenter", "Attributes", "Meta", "NodeClass", "NodePool", "NodeResources":
		return true, nil
	default:
		return false, nil
	}
}

// HashIncludeMap is used to denylist uniquely identifying node map keys from being
// included in the computed node class.
func (n Node) HashIncludeMap(field string, k, v interface{}) (bool, error) {
	key, ok := k.(string)
	if !ok {
		return false, fmt.Errorf("map key %v not a string", k)
	}

	switch field {
	case "Attributes":
		return scopeOfKey("attr."+key) == NodeValueOfClass, nil
	case "Meta":
		return scopeOfKey("meta."+key) == NodeValueOfClass, nil
	default:
		return false, fmt.Errorf("unexpected map field: %v", field)
	}
}

// HashInclude is used to denylist uniquely identifying node fields from being
// included in the computed node class.
func (n NodeResources) HashInclude(field string, v interface{}) (bool, error) {
	switch field {
	case "Devices":
		return true, nil
	default:
		return false, nil
	}
}

// HashInclude is used to denylist uniquely identifying node fields from being
// included in the computed node class.
func (n NodeDeviceResource) HashInclude(field string, v interface{}) (bool, error) {
	switch field {
	case "Vendor", "Type", "Name", "Attributes":
		return true, nil
	default:
		return false, nil
	}
}

// HashIncludeMap is used to denylist uniquely identifying node map keys from being
// included in the computed node class.
func (n NodeDeviceResource) HashIncludeMap(field string, k, v interface{}) (bool, error) {
	key, ok := k.(string)
	if !ok {
		return false, fmt.Errorf("map key %v not a string", k)
	}

	switch field {
	case "Attributes":
		return !IsUniqueNamespace(key), nil
	default:
		return false, fmt.Errorf("unexpected map field: %v", field)
	}
}

// EscapedConstraints takes a set of constraints and returns the set that
// escapes computed node classes.
func EscapedConstraints(constraints []*Constraint) []*Constraint {
	var escaped []*Constraint
	for _, c := range constraints {
		if TargetScope(c.LTarget) != NodeValueOfClass || TargetScope(c.RTarget) != NodeValueOfClass {
			escaped = append(escaped, c)
		}
	}

	return escaped
}
