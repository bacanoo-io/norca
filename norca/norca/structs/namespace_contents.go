// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"net/http"
	"strings"
)

// NamespaceContents counts what keeps a namespace from being deleted. What is
// not in it goes with the namespace, such as its network policies, or ends by
// itself, such as its dead jobs. It has counts only: who may delete a namespace
// or a tenant is told no name of a secret by it.
type NamespaceContents struct {
	Namespace string

	Jobs             int // that are not dead
	DeadJobs         int // they keep no namespace
	Volumes          int
	Variables        int
	Objects          int // custom objects, without the operations of Rigger
	Operations       int // running operations of Rigger
	ExternalServices int

	// Secrets and SecretEngines go with the namespace when the request says so.
	Secrets       int
	SecretEngines int

	// SecretLeases are the leases of the engines that are not revoked. Their
	// credentials work until then, so they keep the engine and the namespace
	// also from a request that deletes the secrets.
	SecretLeases int
}

// HasSecrets reports whether the namespace has something that is deleted with
// it only when the request says so.
func (c *NamespaceContents) HasSecrets() bool {
	return c.Secrets > 0 || c.SecretEngines > 0
}

// SecretsString names the secrets and the secret engines with their counts.
func (c *NamespaceContents) SecretsString() string {
	return namespaceCounts([]namespaceCount{{c.Secrets, "secret(s)"}, {c.SecretEngines, "secret engine(s)"}})
}

// String names what is in the namespace, "" when nothing keeps it.
func (c *NamespaceContents) String() string {
	return c.held(false)
}

func (c *NamespaceContents) held(purgeSecrets bool) string {
	counts := []namespaceCount{
		{c.Jobs, "job(s) that are not dead"},
		{c.Volumes, "volume(s)"},
		{c.Variables, "variable(s)"},
		{c.Objects, "object(s)"},
		{c.Operations, "running operation(s) of Rigger"},
		{c.ExternalServices, "external service(s)"},
	}
	if !purgeSecrets {
		counts = append(counts, namespaceCount{c.Secrets, "secret(s)"}, namespaceCount{c.SecretEngines, "secret engine(s)"})
	}
	return namespaceCounts(counts)
}

type namespaceCount struct {
	n    int
	what string
}

func namespaceCounts(counts []namespaceCount) string {
	var parts []string
	for _, c := range counts {
		if c.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", c.n, c.what))
		}
	}
	return strings.Join(parts, ", ")
}

// CheckNamespaceDelete returns the error of the deletion of the namespaces, which
// says all that keeps each of them, or nil when they can be deleted. purgeSecrets
// is NamespaceDeleteRequest.PurgeSecrets.
func CheckNamespaceDelete(contents []*NamespaceContents, purgeSecrets bool) error {
	var msgs []string
	var hint bool
	for _, c := range contents {
		held := c.held(purgeSecrets)
		if held == "" && c.SecretLeases == 0 {
			continue
		}
		msg := fmt.Sprintf("namespace %q can't be deleted", c.Namespace)
		if held != "" {
			msg += ", it still has " + held
		}
		if c.SecretLeases > 0 {
			msg += fmt.Sprintf("; %d lease(s) of its secret engines are not revoked, look at them with "+
				"\"norca secret lease list -namespace %s\" and revoke them first with "+
				"\"norca secret lease revoke -namespace %s -engine <engine>\"", c.SecretLeases, c.Namespace, c.Namespace)
		}
		msgs = append(msgs, msg)
		hint = hint || !purgeSecrets && c.HasSecrets()
	}
	if len(msgs) == 0 {
		return nil
	}
	if hint {
		msgs = append(msgs, "-purge-secrets (purge_secrets in the API) deletes the secrets and the secret engines with the namespace")
	}
	return NewErrRPCCoded(http.StatusConflict, strings.Join(msgs, "; "))
}
