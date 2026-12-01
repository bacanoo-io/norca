// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package eval

// The names of parameters of functions of the standard library.
const (
	paramList    = "list"
	paramReplace = "replace"
)

// runtimeParams are, by function, the parameters that take a runtime value
// (design 4.2): those that move a value as it is (into a list, a map, a
// string, an encoder). Every other parameter, and every parameter of a
// function not named here, reads its value and refuses one (guard):
// a comparison, a test of emptiness, a change of case or a length would read
// the placeholder, not what the node gives. A variadic parameter is named
// for all its arguments.
var runtimeParams = map[string][]string{
	"can": {"expression"}, "try": {"expressions"}, "issensitive": {attrValue},

	"chunklist": {paramList}, "coalescelist": {"vals"}, "concat": {"seqs"}, "element": {paramList},
	"flatten": {paramList}, "keys": {"inputMap"}, "lookup": {"inputMap", "default"}, "merge": {"maps"},
	"reverse": {paramList}, "setproduct": {"sets"}, "setunion": {"first_set", "other_sets"}, "slice": {paramList},
	"values": {"mapping"}, "zipmap": {"keys", "values"},

	// length reads the length of a string itself, and so refuses a runtime
	// value that is a string.
	"length": {attrValue},

	"join": {"separator", "lists"}, "replace": {paramReplace}, "regex_replace": {paramReplace},
	"templatefile": {"vars"},

	"tolist": {"v"}, "tomap": {"v"}, "toset": {"v"}, "tostring": {"v"},

	"jsonencode": {attrValue}, "natsconf": {attrValue}, "tomlencode": {attrValue}, "yamlencode": {attrValue},
}
