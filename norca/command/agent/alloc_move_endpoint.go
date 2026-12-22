// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// allocMove handles PUT and POST /v1/allocation/:id/move: it moves the
// allocation to a node or a datacenter, or only checks the move. A refusal is a
// result, not an error. The body is required and may have no unknown key, so that
// a request that lost its body, or a dry run that is spelled wrong, does not move
// the allocation to a node nobody asked for.
func (s *HTTPServer) allocMove(allocID string, resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	if req.Method != http.MethodPost && req.Method != http.MethodPut {
		return nil, CodedError(http.StatusMethodNotAllowed, ErrInvalidMethod)
	}

	// Only these fields: the region, the namespace and the token come from the
	// request, as everywhere.
	var body struct {
		AllocID, NodeID, Datacenter string
		DryRun, Force               bool
	}
	if req.Body == http.NoBody {
		return nil, CodedError(http.StatusBadRequest, "Request body is empty")
	}
	dec := json.NewDecoder(req.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return nil, CodedError(http.StatusBadRequest, fmt.Sprintf("invalid body: %s", err))
	}
	if body.AllocID != "" && body.AllocID != allocID {
		return nil, CodedError(http.StatusBadRequest,
			fmt.Sprintf("the allocation ID %q of the body is not the one of the path", body.AllocID))
	}

	args := structs.AllocMoveRequest{
		AllocID:    allocID,
		NodeID:     body.NodeID,
		Datacenter: body.Datacenter,
		DryRun:     body.DryRun,
		Force:      body.Force,
	}
	s.parseWriteRequest(req, &args.WriteRequest)

	var reply structs.AllocMoveResponse
	if err := s.agent.RPC("Alloc.Move", &args, &reply); err != nil {
		return nil, err
	}
	setIndex(resp, reply.Index)
	return reply.Result, nil
}
