// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package a

import (
	"fmt"
	"strings"

	hclog "github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

type notFound struct{}

func (*notFound) Error() string { return "not found" }

type stub = structs.Allocation

func methodValues(logger hclog.Logger, name string, err error, quiet bool) {
	logf := logger.Warn
	if quiet {
		logf = logger.Debug
	}
	logf("Failed to start "+name, "err", err)                            // want `message is not a constant` `key "err"`
	(logger.Warn)("Failed to start the task")                            // want `starts with a capital letter`
	hclog.Logger.Warn(logger, "Failed to start", "err", err)             // want `starts with a capital letter` `key "err"`
	hclog.Logger.Log(logger, hclog.Level(2), "stopped", "ns", "default") // want `key "ns"`

	other := notALogger{}.Info
	other("Not a "+name, "err", err)
}

func sprint(logger hclog.Logger, name string, err error, args ...any) {
	logger.Error(fmt.Sprint(err))                  // want `message built with fmt`
	logger.Error(fmt.Sprintln(name, " stopped"))   // want `message built with fmt`
	logger.Error(fmt.Sprintf("stopped: %s", name)) // want `message built with fmt`
}

func ignoreAtTheEnd(logger hclog.Logger, line string, err error) {
	logger.Error(line)                                    //logcheck:ignore a line of a plugin
	logger.Error("Failed to read the plugin", "err", err) // want `starts with a capital letter` `key "err"`
}

func keyForms(logger hclog.Logger) {
	logger.Info("two underscores", "alloc__id", "1") // want `key "alloc__id" is not lower snake_case$`
	logger.Info("slash", "alloc/id", "1")            // want `key "alloc/id" is not lower snake_case$`
	logger.Info("empty", "", "1")                    // want `key "" is not lower snake_case$`
	logger.Info("trailing", "alloc_id_", "1")        // want `key "alloc_id_" is not lower snake_case$`
}

func errorTypes(logger hclog.Logger, e *notFound) {
	logger.Info("a concrete error type", "reason", e) // want `holds an error`
	logger.Info("a concrete error type", "error", e)
}

func objectForms(logger hclog.Logger, a *stub, list []*structs.Allocation, byID map[string]*structs.Job, ids []string) {
	logger.Info("an alias", "alloc_id", a)                    // want `a whole Allocation is logged: log its ID as "alloc_id"`
	logger.Info("a list", "allocs", list)                     // want `whole Allocations are logged: log the ID of each`
	logger.Info("a map", "jobs", byID)                        // want `whole Jobs are logged: log the ID of each`
	logger.Info("formatted", "allocs", hclog.Fmt("%v", list)) // want `a Allocation is formatted as a whole`
	logger.Info("ids", "allocs", ids)
}

func secretForms(logger hclog.Logger, token *structs.ACLToken, login *structs.Login) {
	logger.Info("a part", "token", token.SecretID[:8])                     // want `SecretID is a secret`
	logger.Info("formatted", "token", fmt.Sprintf("<%s>", token.SecretID)) // want `SecretID is a secret`
	logger.Info("lazily", "token", hclog.Fmt("%s", token.SecretID))        // want `SecretID is a secret`
	logger.Info("joined", "token", "id "+token.SecretID)                   // want `SecretID is a secret`
	logger.Info("cut", "token", strings.TrimSpace(token.SecretID))         // want `SecretID is a secret`
	logger.Info("bytes", "token", []byte(token.SecretID))                  // want `SecretID is a secret`
	logger.Info("listed", "tokens", []string{"a", token.SecretID})         // want `SecretID is a secret`
	logger.Info("another one", "token", login.LoginToken)                  // want `LoginToken is a secret`
	logger.Info("length", "token_length", len(token.SecretID), "has_token", token.SecretID != "")
	logger.Info("prefix", "is_uuid", strings.HasPrefix(token.SecretID, "a"))
	logger.Info("looked up", "accessor_id", accessorOf(token.SecretID))
}

func accessorOf(secret string) string { return "" }

type holder struct{ nodeSecret string }

func secretOfThePackage(logger hclog.Logger, h holder) {
	logger.Info("a field of the package", "secret", h.nodeSecret) // want `nodeSecret is a secret`
}

func percent(logger hclog.Logger) {
	logger.Info("the disk is 90% full")
	logger.Info("the copy is 50% done")
	logger.Info("the value is %5.2f") // want `message holds a format verb`
}

func spread(logger hclog.Logger, alloc *structs.Allocation, owner string, name bool, more ...any) {
	args := []any{"exec_id", "1", "task", "web", "ns", "default"} // want `key "ns"`
	if name {
		args = append(args, "job", "j", "task", "other", "owner", owner) // want `key "job"` `key "task" is logged twice`
	} else {
		args = append(args, "owner", owner)
	}
	logger.Info("two branches", args...)
	logger.Info("the same pairs again", args...)

	var odd = []any{"alloc_id"} // want `odd number of key/value arguments \(1\)`
	logger.Info("odd", odd...)

	logger.With(append([]any{"alloc", alloc.ID}, more...)...).Info("nested") // want `key "alloc"`
	logger.Info("literal", []any{"camelCase", 1}...)                         // want `key "camelCase"`

	key := "k"
	forwarded := append(more, key, 1)
	logger.Info("an adapter", forwarded...) //logcheck:ignore pairs of another API

	unused := []any{"err", "not a call of the logger"}
	_ = unused
}

func replaced(logger hclog.Logger) {
	args := []any{"task", "a"}
	logger.Info("one", args...)
	args = []any{"task", "b"}
	logger.Info("two", args...)
}
