// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/seal"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	metrics "github.com/hashicorp/go-metrics"
)

// isLocalServer reports whether a server name (with or without the region
// suffix of its Serf name) or ID names this server.
func (s *Server) isLocalServer(id string) bool {
	if id == s.config.NodeName || id == s.config.NodeID || id == string(s.config.RaftConfig.LocalID) {
		return true
	}
	return s.serf != nil && id == s.LocalMember().Name
}

// findServer returns a server of the region by ID, Serf name, or node name.
func (s *Server) findServer(id string) (*serverParts, error) {
	target, err := s.getServer(id)
	if err != nil {
		if alt, err2 := s.getServer(id + "." + s.Region()); err2 == nil {
			return alt, nil
		}
	}
	return target, err
}

// SealStatus returns the seal status of one server (ServerID) or of every
// server of the region. It needs operator:read.
func (op *Operator) SealStatus(args *structs.SealStatusRequest, reply *structs.SealStatusResponse) error {
	authErr := op.srv.Authenticate(op.ctx, args)
	if region := args.RequestRegion(); region != op.srv.Region() {
		return structs.NewErrRegionNotServed(region)
	}
	op.srv.MeasureRPCRate("operator", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	if aclObj, err := op.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowOperatorRead() {
		return structs.ErrPermissionDenied
	}

	if args.ServerID != "" && !op.srv.isLocalServer(args.ServerID) {
		target, err := op.srv.findServer(args.ServerID)
		if err != nil {
			return err
		}
		return op.srv.forwardServer(target, "Operator.SealStatus", args, reply)
	}

	if cfg, err := op.srv.State().SealConfig(nil); err != nil {
		return err
	} else {
		reply.Config = cfg.Stub()
	}
	reply.Servers = []*structs.ServerSealStatus{op.srv.seal.status()}
	if args.ServerID == "" {
		op.srv.peerLock.RLock()
		peers := make([]*serverParts, 0, len(op.srv.localPeers))
		for _, p := range op.srv.localPeers {
			if !op.srv.isLocalServer(p.ID) {
				peers = append(peers, p.Copy())
			}
		}
		op.srv.peerLock.RUnlock()

		for _, p := range peers {
			req := *args
			req.ServerID = p.ID
			req.AllowStale = true
			var resp structs.SealStatusResponse
			if err := op.srv.forwardServer(p, "Operator.SealStatus", &req, &resp); err != nil || len(resp.Servers) == 0 {
				msg := "no status"
				if err != nil {
					msg = err.Error()
				}
				reply.Servers = append(reply.Servers, &structs.ServerSealStatus{
					ID: p.ID, Name: p.Name, Address: p.Addr.String(), Error: msg,
				})
				continue
			}
			reply.Servers = append(reply.Servers, resp.Servers[0])
		}
	}
	sort.Slice(reply.Servers, func(i, j int) bool { return reply.Servers[i].Name < reply.Servers[j].Name })
	op.srv.setQueryMeta(&reply.QueryMeta)
	reply.Index, _ = op.srv.State().Index("seal_config")
	return nil
}

// SealUnseal enters one unseal share on a server, or discards the shares
// entered so far (Reset). It needs operator:write. The share is never
// logged.
func (op *Operator) SealUnseal(args *structs.SealUnsealRequest, reply *structs.SealUnsealResponse) (retErr error) {
	authErr := op.srv.Authenticate(op.ctx, args)
	if region := args.RequestRegion(); region != op.srv.Region() {
		return structs.NewErrRegionNotServed(region)
	}
	audit := op.srv.auditCall("Operator.SealUnseal", args)
	defer audit.done(&retErr)
	op.srv.MeasureRPCRate("operator", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	if aclObj, err := op.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowOperatorWrite() {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "seal", "unseal"}, time.Now())

	if args.ServerID != "" && !op.srv.isLocalServer(args.ServerID) {
		target, err := op.srv.findServer(args.ServerID)
		if err != nil {
			return err
		}
		audit.forwarded()
		return op.srv.forwardServer(target, "Operator.SealUnseal", args, reply)
	}

	m := op.srv.seal
	switch {
	case args.Reset:
		m.unsealer.ResetProgress()
	case args.Key == "":
		return structs.NewErrRPCCoded(http.StatusBadRequest, "an unseal share is required")
	default:
		share, err := decodeShare(args.Key)
		if err != nil {
			return structs.NewErrRPCCoded(http.StatusBadRequest, err.Error())
		}
		err = m.unseal(share)
		clear(share)
		switch {
		case errors.Is(err, seal.ErrInvalidShare):
			return structs.NewErrRPCCoded(http.StatusBadRequest, err.Error())
		case errors.Is(err, seal.ErrUnsealFailed):
			op.logger.Warn("unseal failed: the shares entered did not reconstruct the unseal key")
			return structs.NewErrRPCCoded(http.StatusBadRequest, err.Error())
		case err != nil:
			return err
		}
	}
	reply.Status = m.status()
	reply.Index, _ = op.srv.State().LatestIndex()
	return nil
}

// decodeShare decodes a base64 unseal share.
func decodeShare(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil {
			if len(b) != seal.ShareSize {
				return nil, seal.ErrInvalidShare
			}
			return b, nil
		}
	}
	return nil, fmt.Errorf("%w: not base64", seal.ErrInvalidShare)
}

// SealRewrapDone records on the leader that a server has wrapped its keys
// with the seals of a rewrap. Only servers may call it, each for itself: a
// server reports in process (sealManager.reportRewrap) and forwards that to the
// leader, so the only report that arrives over a connection is the one a
// follower forwarded to the leader. No ACL token stands for a server, and a
// management token is not one either.
func (op *Operator) SealRewrapDone(args *structs.SealRewrapDoneRequest, reply *structs.GenericResponse) error {
	authErr := op.srv.Authenticate(op.ctx, args)
	if err := validateTLSCertificateLevel(op.srv, op.ctx, tlsCertificateLevelServer); err != nil {
		return err
	}
	if err := op.sealRewrapReporter(args); err != nil {
		return err
	}
	if done, err := op.srv.forward("Operator.SealRewrapDone", args, args, reply); done {
		return err
	}
	op.srv.MeasureRPCRate("operator", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	if args.RewrapID == "" || args.ServerID == "" {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "rewrap and server IDs are required")
	}
	_, index, err := op.srv.raftApply(structs.SealRewrapDoneRequestType|structs.IgnoreUnknownTypeFlag, args)
	if err != nil {
		return err
	}
	reply.Index = index
	return nil
}

// sealRewrapReporter checks, before a rewrap report is forwarded, that it
// can be the report of the server it names.
func (op *Operator) sealRewrapReporter(args *structs.SealRewrapDoneRequest) error {
	local := op.srv.seal.localID()
	if op.ctx == nil {
		// The report of this server, made in process.
		if args.ServerID != local {
			return structs.NewErrRPCCoded(http.StatusBadRequest, "a server reports a rewrap for itself only")
		}
		return nil
	}
	// A report over a connection: a follower forwarded its own to the
	// leader. A follower takes none (it would forward it as its own), no
	// other region has anything to report here, and nobody reports for the
	// leader but the leader itself.
	if args.RequestRegion() != op.srv.Region() || !op.srv.IsLeader() || args.ServerID == local {
		return structs.ErrPermissionDenied
	}
	future := op.srv.raft.GetConfiguration()
	if err := future.Error(); err != nil {
		return err
	}
	member := false
	for _, server := range future.Configuration().Servers {
		if string(server.ID) == args.ServerID {
			member = true
			break
		}
	}
	if !member {
		return structs.ErrPermissionDenied
	}

	// Whoever sent the report, the server it names is asked whether it is
	// true, over the connection this server makes to the address that
	// server has in Serf: neither the address nor the certificate of the
	// sender is taken for it.
	target, err := op.srv.getServer(args.ServerID)
	if err != nil || target.ID != args.ServerID {
		op.logger.Warn("rewrap report refused: the server it names is not reachable to confirm it",
			"rewrap_id", args.RewrapID, "server_id", args.ServerID, "error", err)
		return structs.ErrPermissionDenied
	}
	confirm := &structs.SealRewrapDoneRequest{
		RewrapID:     args.RewrapID,
		ServerID:     args.ServerID,
		Sealed:       args.Sealed,
		WriteRequest: structs.WriteRequest{Region: op.srv.Region()},
	}
	if err := op.srv.forwardServer(target, "Operator.SealRewrapConfirm", confirm, &structs.GenericResponse{}); err != nil {
		op.logger.Warn("rewrap report refused: the server it names does not confirm it",
			"rewrap_id", args.RewrapID, "server_id", args.ServerID, "sealed", args.Sealed, "error", err)
		return structs.ErrPermissionDenied
	}
	return nil
}

// SealRewrapConfirm answers the leader whether a rewrap report about this
// server is true: without an error when this server, in this process, has
// wrapped its keys with the seals of the rewrap, or has found that it can't
// take part in it (Sealed set). It is an internal RPC of the servers of the
// region, is never forwarded and changes nothing; the leader calls it before it
// records a report that reached it over a connection (sealRewrapReporter).
func (op *Operator) SealRewrapConfirm(args *structs.SealRewrapDoneRequest, reply *structs.GenericResponse) error {
	if err := validateTLSCertificateLevel(op.srv, op.ctx, tlsCertificateLevelServer); err != nil {
		return err
	}
	if args.RequestRegion() != op.srv.Region() || args.ServerID != op.srv.seal.localID() {
		return structs.ErrPermissionDenied
	}
	if args.RewrapID == "" || !op.srv.seal.rewrapStateIs(args.RewrapID, args.Sealed) {
		return structs.NewErrRPCCoded(http.StatusConflict, "this server did not report that for the rewrap")
	}
	return nil
}

// Rewrap moves the keys of the region to another seal online (Norca): every
// server adds wraps of the new seal to its keys, and once all are done the
// old wraps are dropped; until then both seals unwrap the keys. A rewrap to
// shares generates the unseal key and returns its shares once. It begins when
// the caller confirms that they arrived (ConfirmRewrap); until then the seals stay
// as they are, and the next rewrap replaces it. In a new region configured with a
// shares seal it initializes the keyring. It needs operator:write.
func (k *Keyring) Rewrap(args *structs.KeyringRewrapRequest, reply *structs.KeyringRewrapResponse) (retErr error) {
	authErr := k.srv.Authenticate(k.ctx, args)
	if done, err := k.srv.forward("Keyring.Rewrap", args, args, reply); done {
		return err
	}
	defer k.srv.auditCall("Keyring.Rewrap", args).done(&retErr)
	k.srv.MeasureRPCRate("keyring", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	if aclObj, err := k.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowOperatorWrite() {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "keyring", "rewrap"}, time.Now())

	resp, err := k.srv.seal.startRewrap(args)
	if err != nil {
		if structs.IsErrSealed(err) {
			return err
		}
		return structs.NewErrRPCCoded(http.StatusBadRequest, err.Error())
	}
	*reply = *resp
	k.logger.Info("keyring rewrap requested", "to", args.To, "rewrap_id", resp.RewrapID)
	return nil
}

// ConfirmRewrap confirms that the shares of a rewrap arrived, which begins the
// rewrap (Norca). It can be repeated. A confirmation of a rewrap that another one
// has replaced is refused, and so is one that the leader can't begin
// (sealManager.confirmRewrap): the shares are void then, and the rewrap is run
// again. It needs operator:write.
func (k *Keyring) ConfirmRewrap(args *structs.KeyringRewrapConfirmRequest, reply *structs.GenericResponse) (retErr error) {
	authErr := k.srv.Authenticate(k.ctx, args)
	if done, err := k.srv.forward("Keyring.ConfirmRewrap", args, args, reply); done {
		return err
	}
	defer k.srv.auditCall("Keyring.ConfirmRewrap", args).done(&retErr)
	k.srv.MeasureRPCRate("keyring", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	if aclObj, err := k.srv.ResolveACL(args); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowOperatorWrite() {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "keyring", "confirm_rewrap"}, time.Now())

	if args.RewrapID == "" {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "the ID of the rewrap is required")
	}
	index, err := k.srv.seal.confirmRewrap(k.srv.shutdownCtx, args.RewrapID)
	if err != nil {
		return err
	}
	reply.Index = index
	return nil
}
