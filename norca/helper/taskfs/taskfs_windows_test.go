// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskfs

import "net"

func dial(path string) (net.Conn, error) { return net.Dial("unix", path) }
