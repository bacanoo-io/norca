// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"slices"
	"text/template/parse"
)

// secretCall is a call of a secret function in a template.
type secretCall struct {
	// ref is the first argument of the call.
	ref string

	// computed is set when the argument is no constant text, so that only the
	// client that renders the template knows it.
	computed bool
}

// secretCalls returns the calls of the given functions in the embedded text of
// the template. One that does not parse counts as one computed call: nothing is
// known of it.
func (t *Template) secretCalls(functions ...string) []secretCall {
	if t == nil || t.EmbeddedTmpl == "" {
		return nil
	}
	// The client parses the text the same way. The functions need no list here:
	// the client refuses a template that calls an unknown one.
	tree := parse.New("")
	tree.Mode = parse.SkipFuncCheck
	trees := map[string]*parse.Tree{}
	if _, err := tree.Parse(t.EmbeddedTmpl, t.LeftDelim, t.RightDelim, trees); err != nil {
		return []secretCall{{computed: true}}
	}
	finder := &secretCallFinder{functions: functions}
	names := make([]string, 0, len(trees))
	for name := range trees {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		finder.list(trees[name].Root)
	}
	return finder.calls
}

// secretCallFinder collects the calls of functions in a parsed template.
type secretCallFinder struct {
	functions []string
	calls     []secretCall
}

func (f *secretCallFinder) list(list *parse.ListNode) {
	if list == nil {
		return
	}
	for _, node := range list.Nodes {
		f.node(node)
	}
}

func (f *secretCallFinder) node(node parse.Node) {
	switch n := node.(type) {
	case *parse.ActionNode:
		f.pipe(n.Pipe)
	case *parse.IfNode:
		f.branch(&n.BranchNode)
	case *parse.RangeNode:
		f.branch(&n.BranchNode)
	case *parse.WithNode:
		f.branch(&n.BranchNode)
	case *parse.TemplateNode:
		f.pipe(n.Pipe)
	case *parse.PipeNode:
		f.pipe(n)
	case *parse.ChainNode:
		f.node(n.Node)
	case *parse.IdentifierNode:
		// A function that is not the first word of a command gets no arguments.
		if slices.Contains(f.functions, n.Ident) {
			f.calls = append(f.calls, secretCall{computed: true})
		}
	}
}

func (f *secretCallFinder) branch(n *parse.BranchNode) {
	f.pipe(n.Pipe)
	f.list(n.List)
	f.list(n.ElseList)
}

func (f *secretCallFinder) pipe(pipe *parse.PipeNode) {
	if pipe == nil {
		return
	}
	for i, cmd := range pipe.Cmds {
		args := cmd.Args
		if name, ok := args[0].(*parse.IdentifierNode); ok && slices.Contains(f.functions, name.Ident) {
			args = args[1:]
			call := secretCall{computed: true}
			if len(args) > 0 {
				call = constantRef(args[0])
			} else if i == 1 {
				// The value of the command before is the last argument.
				call = constantRef(&parse.PipeNode{Cmds: pipe.Cmds[:1]})
			}
			f.calls = append(f.calls, call)
		}
		for _, arg := range args {
			f.node(arg)
		}
	}
}

// constantRef returns the call for an argument: a text, which may be in
// parentheses, or anything else, which is computed.
func constantRef(node parse.Node) secretCall {
	switch n := node.(type) {
	case *parse.StringNode:
		return secretCall{ref: n.Text}
	case *parse.PipeNode:
		if len(n.Decl) == 0 && len(n.Cmds) == 1 && len(n.Cmds[0].Args) == 1 {
			return constantRef(n.Cmds[0].Args[0])
		}
	}
	return secretCall{computed: true}
}
