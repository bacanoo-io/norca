// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"net/http"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// checkNodeRPCRegion refuses a node RPC that would cross a region boundary:
// the RPCs that only client nodes call about themselves (registration,
// status, allocation updates and pulls, events, tokens and claims for their
// allocations) stay in the region of the node. A node registered in another
// region would attract placements there that it can never run.
//
// The endpoints call it before forwarding to the leader, so it runs on the
// first server the node reached and again on the leader:
//
//   - A request that names another region than the server's is refused with
//     the error of every request for another region: every region is its
//     own cluster.
//   - With TLS and verify_server_hostname, the connection must carry a
//     client or server certificate of this region. The TLS handshake
//     already refuses the certificates of other regions; this check keeps
//     the rule at the endpoint as well, and does not rely on the Forwarded
//     flag of the request, which the caller can set.
//
// Without verify_server_hostname the certificate names nothing reliable, and
// only the first rule applies.
func (s *Server) checkNodeRPCRegion(ctx *RPCContext, info structs.RPCInfo) error {
	// An empty region is refused by forward with its own error.
	if region := info.RequestRegion(); region != "" && region != s.Region() {
		return structs.NewErrRegionNotServed(region)
	}
	if err := validateTLSCertificateLevel(s, ctx, tlsCertificateLevelClient); err != nil {
		return structs.NewErrRPCCodedf(http.StatusForbidden, "node RPCs stay in their region: %v", err)
	}
	return nil
}
