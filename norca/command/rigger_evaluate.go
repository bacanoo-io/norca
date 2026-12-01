// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"strings"

	"github.com/bacanoo-io/norca/norca/norca"
)

// RiggerEvaluateCommand is the hidden command rigger-evaluate: the process a
// server evaluates the modules and stacks of a Rigger operation in
// (design/rig-integration.md 4.6d). The server starts its own binary so;
// nobody else runs it.
type RiggerEvaluateCommand struct{}

func (c *RiggerEvaluateCommand) Help() string {
	helpText := `
Usage: norca rigger-evaluate -memory <bytes>

  The process a Norca server evaluates the modules and stacks of one Rigger
  operation in. The server starts it and sends it the evaluations on its
  standard input; it answers on its standard output until its standard input
  ends. Not run by hand.

  On Linux it bounds its own memory before the first evaluation: its address
  space may grow by the memory, and the memory is the soft limit of its heap
  (GOMEMLIMIT). On every system an eighth of the memory, at least 8 MiB and
  at most 256 MiB, bounds its stack.

Options:

  -memory <bytes>
    The memory the process may take; rigger.evaluation_max_memory of the
    server configuration.
`
	return strings.TrimSpace(helpText)
}

func (c *RiggerEvaluateCommand) Synopsis() string {
	return "Evaluate Rigger modules for a server (run by the server)"
}

func (c *RiggerEvaluateCommand) Run(args []string) int {
	return norca.ServeRiggerEvaluations(args)
}
