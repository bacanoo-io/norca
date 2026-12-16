// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package norcaapi implements the ports of Rigger (package host) over Norca.
//
// It holds the decoders of jobs and resources by Norca's own parsers
// (jobspec2, resourcespec) and the kinds they apply, which the rigger
// program evaluates with and the servers apply with; the conversions
// between the release API and the ports, which the servers use (ApplyRequest,
// PlanOf, CurrentOf, ...); the inspector of services the servers plan with;
// and the release API as norca rigger reads and changes a release by hand
// (Releases). What an apply changes only the servers decide.
package norcaapi
