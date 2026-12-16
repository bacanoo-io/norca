// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

// StackLabel is the label of a secret that records the stack it is of
// (host.Secret.Owner), "<namespace>/<name>". A person hands a secret to
// another stack by setting it (norca secret put -label).
const StackLabel = "rigger.stack"
