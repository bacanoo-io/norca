// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"fmt"
	"strings"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/posener/complete"
)

type NamespaceDeleteCommand struct {
	Meta
}

func (c *NamespaceDeleteCommand) Help() string {
	helpText := `
Usage: norca namespace delete [options] <namespace>

  Delete is used to remove a namespace.

  If ACLs are enabled, this command requires a management ACL token.

  A namespace is deleted when nothing is left in it. Jobs that are not dead,
  volumes, variables, objects, external services, secrets and secret engines
  keep it, and the error says how many of each are left. Its service intentions
  and network policies are deleted with it.

General Options:

  ` + generalOptionsUsage(usageOptsDefault|usageOptsNoNamespace) + `

Delete Options:

  -purge-secrets
    Delete the secrets of the namespace, with all of their versions, and its
    secret engines, with their roles and configuration, together with the
    namespace, after a question. They can't be restored. A secret engine whose
    leases are not revoked keeps the namespace: revoke them first with
    "norca secret lease revoke -namespace <namespace> -engine <engine>".

  -yes
    Automatic yes to prompts. Only -purge-secrets asks a question: without it
    this option changes nothing.
`
	return strings.TrimSpace(helpText)
}

func (c *NamespaceDeleteCommand) AutocompleteFlags() complete.Flags {
	return mergeAutocompleteFlags(c.Meta.AutocompleteFlags(FlagSetClient),
		complete.Flags{
			"-purge-secrets": complete.PredictNothing,
			"-yes":           complete.PredictNothing,
		})
}

func (c *NamespaceDeleteCommand) AutocompleteArgs() complete.Predictor {
	filter := map[string]struct{}{"default": {}}
	return NamespacePredictor(c.Meta.Client, filter)
}

func (c *NamespaceDeleteCommand) Synopsis() string {
	return "Delete a namespace"
}

func (c *NamespaceDeleteCommand) Name() string { return "namespace delete" }

func (c *NamespaceDeleteCommand) Run(args []string) int {
	var purgeSecrets, autoYes bool
	flags := c.Meta.FlagSet(c.Name(), FlagSetClient)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	flags.BoolVar(&purgeSecrets, "purge-secrets", false, "")
	flags.BoolVar(&autoYes, "yes", false, "")

	if err := flags.Parse(args); err != nil {
		return 1
	}

	// Check that we got one argument
	args = flags.Args()
	if l := len(args); l != 1 {
		c.Ui.Error("This command takes one argument: <namespace>")
		c.Ui.Error(commandErrorText(c))
		return 1
	}

	namespace := args[0]

	// Get the HTTP client
	client, err := c.Meta.Client()
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error initializing client: %s", err))
		return 1
	}

	if purgeSecrets && !autoYes {
		if code, ok := c.confirmPurge(namespace); !ok {
			return code
		}
	}

	_, err = client.Namespaces().DeleteOpts(namespace, &api.NamespaceDeleteOptions{PurgeSecrets: purgeSecrets}, nil)
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error deleting namespace: %s", err))
		return 1
	}

	c.Ui.Output(fmt.Sprintf("Successfully deleted namespace %q!", namespace))
	return 0
}

// confirmPurge asks whether the secrets are to be deleted, and returns the exit code
// when they are not.
func (c *NamespaceDeleteCommand) confirmPurge(namespace string) (int, bool) {
	c.Ui.Output(fmt.Sprintf("The secrets of the namespace %q are deleted with all of their versions, and its secret\n"+
		"engines with their roles and configuration. They can't be restored. The credentials that the\n"+
		"engines made have to be revoked before; what the engines set up at their targets, such as\n"+
		"databases, stays there.", namespace))
	answer, err := c.Ui.Ask(fmt.Sprintf("Are you sure you want to delete the namespace %q and its secrets? [y/N]", namespace))
	switch {
	case err != nil:
		c.Ui.Error(fmt.Sprintf("Failed to parse answer: %v", err))
		return 1, false
	case answer == "y":
		return 0, true
	case strings.HasPrefix(strings.ToLower(answer), "y"):
		c.Ui.Output("For confirmation, an exact 'y' is required.")
	default:
		c.Ui.Output("Cancelling namespace deletion")
	}
	return 0, false
}
