// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/command/agent"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/require"
)

func TestACLBindingRuleUpdateCommand_Run(t *testing.T) {
	ci.Parallel(t)

	// Build a test server with ACLs enabled.
	srv, _, url := testServer(t, false, func(c *agent.Config) {
		c.ACL.Enabled = true
	})
	defer srv.Shutdown()

	// Wait for the server to start fully and ensure we have a bootstrap token.
	testutil.WaitForLeader(t, srv.Agent.RPC)
	rootACLToken := srv.RootToken
	require.NotNil(t, rootACLToken)

	ui := cli.NewMockUi()
	cmd := &ACLBindingRuleUpdateCommand{
		Meta: Meta{
			Ui:          ui,
			flagAddress: url,
		},
	}

	// Try calling the command without setting an ACL binding rule ID arg.
	must.Eq(t, 1, cmd.Run([]string{"-address=" + url}))
	must.StrContains(t, ui.ErrorWriter.String(), "This command takes one argument")

	ui.OutputWriter.Reset()
	ui.ErrorWriter.Reset()

	// Try calling the command with an ACL binding rule ID that does not exist.
	code := cmd.Run([]string{"-address=" + url, "-token=" + rootACLToken.SecretID, "catch-me-if-you-can"})
	must.Eq(t, 1, code)
	must.StrContains(t, ui.ErrorWriter.String(), "ACL binding rule not found")

	ui.OutputWriter.Reset()
	ui.ErrorWriter.Reset()

	// Create an ACL auth method that can be referenced within the ACL binding
	// rule.
	aclAuthMethod := structs.ACLAuthMethod{
		Name:        "acl-binding-rule-cli-test",
		Type:        "OIDC",
		MaxTokenTTL: 10 * time.Hour,
	}
	err := srv.Agent.Server().State().UpsertACLAuthMethods(10, []*structs.ACLAuthMethod{&aclAuthMethod})
	must.NoError(t, err)

	// Create an ACL binding rule.
	aclBindingRule := structs.ACLBindingRule{
		ID:         uuid.Generate(),
		AuthMethod: "acl-binding-rule-cli-test",
		BindType:   "role",
		BindName:   "engineering",
	}
	err = srv.Agent.Server().State().UpsertACLBindingRules(20,
		[]*structs.ACLBindingRule{&aclBindingRule}, false)
	must.NoError(t, err)

	// Try a merge update without setting any parameters to update.
	code = cmd.Run([]string{"-address=" + url, "-token=" + rootACLToken.SecretID, aclBindingRule.ID})
	must.Eq(t, 1, code)
	must.StrContains(t, ui.ErrorWriter.String(), "Please provide at least one update for the ACL binding rule")

	ui.OutputWriter.Reset()
	ui.ErrorWriter.Reset()

	// Update the description using the merge method.
	code = cmd.Run([]string{
		"-address=" + url, "-token=" + rootACLToken.SecretID, "-description=badger-badger-badger", aclBindingRule.ID})
	must.Eq(t, 0, code)
	s := ui.OutputWriter.String()
	must.StrContains(t, s, aclBindingRule.ID)
	must.StrContains(t, s, "badger-badger-badger")
	must.StrContains(t, s, "acl-binding-rule-cli-test")
	must.StrContains(t, s, "role")
	must.StrContains(t, s, "engineering")

	ui.OutputWriter.Reset()
	ui.ErrorWriter.Reset()

	code = cmd.Run([]string{
		"-address=" + url, "-token=" + rootACLToken.SecretID, "-no-merge", "-bind-name=engineering-updated", aclBindingRule.ID})
	must.Eq(t, 1, code)
	must.StrContains(t, ui.ErrorWriter.String(), "ACL binding rule bind type must be specified using the -bind-type flag")

	// Update the binding-rule using no-merge with all required flags set.
	code = cmd.Run([]string{
		"-address=" + url, "-token=" + rootACLToken.SecretID, "-no-merge", "-description=badger-badger-badger",
		"-bind-name=engineering-updated", "-bind-type=policy", aclBindingRule.ID})
	must.Eq(t, 0, code)
	s = ui.OutputWriter.String()
	must.StrContains(t, s, aclBindingRule.ID)
	must.StrContains(t, s, "badger-badger-badger")
	must.StrContains(t, s, "acl-binding-rule-cli-test")
	must.StrContains(t, s, "policy")
	must.StrContains(t, s, "engineering-updated")

	ui.OutputWriter.Reset()
	ui.ErrorWriter.Reset()
}

// Which flags are given counts, not whether they have a value.
func TestACLBindingRuleUpdateCommand_ClearFields(t *testing.T) {
	ci.Parallel(t)

	srv, _, url := testServer(t, false, func(c *agent.Config) { c.ACL.Enabled = true })
	defer srv.Shutdown()
	testutil.WaitForLeader(t, srv.Agent.RPC)
	state := srv.Agent.Server().State()

	method := &structs.ACLAuthMethod{Name: "sso", Type: "OIDC", MaxTokenTTL: time.Hour}
	must.NoError(t, state.UpsertACLAuthMethods(10, []*structs.ACLAuthMethod{method}))
	rule := &structs.ACLBindingRule{
		ID: uuid.Generate(), Description: "admins", AuthMethod: "sso", Selector: "admins in list.groups",
		BindType: "role", BindName: "site-admin",
	}
	must.NoError(t, state.UpsertACLBindingRules(20, []*structs.ACLBindingRule{rule}, false))

	run := func(args ...string) *structs.ACLBindingRule {
		t.Helper()
		ui := cli.NewMockUi()
		cmd := &ACLBindingRuleUpdateCommand{Meta: Meta{Ui: ui, flagAddress: url}}
		args = append([]string{"-address=" + url, "-token=" + srv.RootToken.SecretID}, args...)
		must.Eq(t, 0, cmd.Run(append(args, rule.ID)), must.Sprint(ui.ErrorWriter.String()))
		got, err := state.GetACLBindingRule(nil, rule.ID)
		must.NoError(t, err)
		return got
	}

	got := run("-bind-type", "management")
	must.Eq(t, "management", got.BindType)
	must.Eq(t, "", got.BindName)
	must.Eq(t, "admins in list.groups", got.Selector)
	must.Eq(t, "admins", got.Description)

	got = run("-selector", "")
	must.Eq(t, "", got.Selector)
	must.Eq(t, "admins", got.Description)

	got = run("-description", "", "-selector", "ops in list.groups")
	must.Eq(t, "", got.Description)
	must.Eq(t, "ops in list.groups", got.Selector)
	must.Eq(t, "management", got.BindType)
}
