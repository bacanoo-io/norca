// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package acl

import (
	"fmt"
	"strings"

	hclscanner "github.com/hashicorp/hcl/hcl/scanner"
	hcltoken "github.com/hashicorp/hcl/hcl/token"
	jsonscanner "github.com/hashicorp/hcl/json/scanner"
	jsontoken "github.com/hashicorp/hcl/json/token"
)

// maxNesting is how deep the blocks and lists of a policy may be nested; the
// policies there are need a few levels.
const maxNesting = 100

// checkNesting refuses rules that are nested deeper than maxNesting. The parser
// calls itself for each level, and a stack overflow ends the program, so this
// reads the tokens before it. The rules are JSON when they begin with a "{", as
// for the parser.
func checkNesting(rules string) error {
	next := hclNesting(rules)
	if strings.HasPrefix(strings.TrimSpace(rules), "{") {
		next = jsonNesting(rules)
	}
	for depth := 0; ; {
		step, done := next()
		if done {
			return nil
		}
		if depth += step; depth > maxNesting {
			return fmt.Errorf("the policy is nested too deep: more than %d levels", maxNesting)
		}
	}
}

// hclNesting returns a function that returns what the next token of the rules
// adds to the depth, and whether it was the last.
func hclNesting(rules string) func() (int, bool) {
	s := hclscanner.New([]byte(rules))
	s.Error = func(hcltoken.Pos, string) {} // the parser reports it
	return func() (int, bool) {
		switch s.Scan().Type {
		case hcltoken.LBRACE, hcltoken.LBRACK:
			return 1, false
		case hcltoken.RBRACE, hcltoken.RBRACK:
			return -1, false
		case hcltoken.EOF:
			return 0, true
		}
		return 0, false
	}
}

// jsonNesting is hclNesting for rules in JSON.
func jsonNesting(rules string) func() (int, bool) {
	s := jsonscanner.New([]byte(rules))
	s.Error = func(jsontoken.Pos, string) {} // the parser reports it
	return func() (int, bool) {
		switch s.Scan().Type {
		case jsontoken.LBRACE, jsontoken.LBRACK:
			return 1, false
		case jsontoken.RBRACE, jsontoken.RBRACK:
			return -1, false
		case jsontoken.EOF:
			return 0, true
		}
		return 0, false
	}
}
