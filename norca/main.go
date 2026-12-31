// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	// These packages have init() funcs which check os.Args and drop directly
	// into their command logic. This is because they are run as separate
	// processes along side of a task. By early importing them we can avoid
	// additional code being imported and thus reserving memory.
	_ "github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/getter"
	_ "github.com/bacanoo-io/norca/norca/client/logmon"
	_ "github.com/bacanoo-io/norca/norca/drivers/docker/docklog"
	_ "github.com/bacanoo-io/norca/norca/drivers/shared/executor"

	// Don't move any other code imports above the import block above!
	"github.com/bacanoo-io/norca/norca/command"
	"github.com/bacanoo-io/norca/norca/version"
	"github.com/bacanoo-io/norca/rigger/httplog"
	"github.com/mitchellh/cli"
)

// cliName is the name of the binary and the CLI shown in help and usage
// output. A copy or symlink of the binary named "nomad" (or "nomad.exe") is
// a documented compatibility alias: the CLI never looks at argv[0], so the
// alias behaves exactly like "norca" and prints nothing extra.
const cliName = "norca"

var (
	// Hidden hides the commands from both help and autocomplete. Commands that
	// users should not be running should be placed here, versus hiding
	// subcommands from the main help, which should be filtered out of the
	// commands above.
	hidden = []string{
		"alloc-status",
		"check",
		"client-config",
		"debug",
		"eval-status",
		"executor",
		"logmon",
		"node-drain",
		"node-status",
		"server-force-leave",
		"server-join",
		"server-members",
		"syslog",
		"docker_logger",
		"operator raft _info",
		"operator raft _logs",
		"operator raft _state",
		"operator snapshot _state",
		"rigger-evaluate",
	}

	// aliases is the list of aliases we want users to be aware of. We hide
	// these form the help output but autocomplete them.
	aliases = []string{
		"fs",
		"init",
		"inspect",
		"logs",
		"plan",
		"validate",
	}

	// Common commands are grouped separately to call them out to operators.
	commonCommands = []string{
		"run",
		"stop",
		"status",
		"alloc",
		"job",
		"node",
		"agent",
	}
)

func main() {
	os.Exit(Run(os.Args[1:]))
}

func Run(args []string) int {
	log.SetOutput(httplog.Writer(os.Stderr)) // the agent sets its own

	if rigger, ok := riggerArgs(args); ok {
		return (&command.RiggerCommand{}).Run(rigger)
	}

	// Create the meta object
	metaPtr := new(command.Meta)
	metaPtr.SetupUi(args)

	// The agent never outputs color
	agentUi := &cli.BasicUi{
		Reader:      os.Stdin,
		Writer:      os.Stdout,
		ErrorWriter: os.Stderr,
	}

	commands := command.Commands(metaPtr, agentUi)
	cli := &cli.CLI{
		Name:                       cliName,
		Version:                    version.GetVersion().FullVersionNumber(true),
		Args:                       args,
		Commands:                   commands,
		HiddenCommands:             hidden,
		Autocomplete:               true,
		AutocompleteNoDefaultFlags: true,
		HelpFunc: groupedHelpFunc(
			cli.BasicHelpFunc(cliName),
		),
		HelpWriter: os.Stdout,
	}

	exitCode, err := cli.Run()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error executing CLI: %s\n", err.Error())
		return 1
	}

	return exitCode
}

// riggerArgs returns the arguments after "rigger" when the command line is
// "norca rigger ...". Rigger parses its own command line (cobra): the
// command line library of norca takes -h, -help and --help anywhere as its
// own, so "norca rigger stack apply -h" printed the help of "norca rigger"
// instead of the help of stack apply. A completion request (COMP_LINE set)
// stays with the library, which completes the commands of norca.
func riggerArgs(args []string) ([]string, bool) {
	if len(args) == 0 || args[0] != "rigger" || os.Getenv("COMP_LINE") != "" {
		return nil, false
	}

	return args[1:], true
}

func groupedHelpFunc(f cli.HelpFunc) cli.HelpFunc {
	return func(commands map[string]cli.CommandFactory) string {
		var b bytes.Buffer
		tw := tabwriter.NewWriter(&b, 0, 2, 6, ' ', 0)

		fmt.Fprintf(tw, "Usage: %s [-version] [-help] [-autocomplete-(un)install] <command> [args]\n\n", cliName)
		fmt.Fprintf(tw, "Common commands:\n")
		for _, v := range commonCommands {
			printCommand(tw, v, commands[v])
		}

		// Filter out common commands and aliased commands from the other
		// commands output
		otherCommands := make([]string, 0, len(commands))
		for k := range commands {
			found := false
			for _, v := range commonCommands {
				if k == v {
					found = true
					break
				}
			}

			for _, v := range aliases {
				if k == v {
					found = true
					break
				}
			}

			if !found {
				otherCommands = append(otherCommands, k)
			}
		}
		sort.Strings(otherCommands)

		fmt.Fprintf(tw, "\n")
		fmt.Fprintf(tw, "Other commands:\n")
		for _, v := range otherCommands {
			printCommand(tw, v, commands[v])
		}

		tw.Flush()

		return strings.TrimSpace(b.String())
	}
}

func printCommand(w io.Writer, name string, cmdFn cli.CommandFactory) {
	cmd, err := cmdFn()
	if err != nil {
		panic(fmt.Sprintf("failed to load %q command: %s", name, err))
	}
	fmt.Fprintf(w, "    %s\t%s\n", name, cmd.Synopsis())
}
