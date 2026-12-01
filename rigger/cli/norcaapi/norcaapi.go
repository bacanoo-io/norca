// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package norcaapi implements the ports of Rigger (package host) over Norca:
// its HTTP API and its job decoder (design 12.1, 12.2). It is public so
// that the deployer can link it.
//
// It holds the decoders of jobs and resources by Norca's own parsers
// (jobspec2, resourcespec) and the kinds they apply, and the adapters of
// the cluster, the release API and the secret store over the HTTP API.
package norcaapi
