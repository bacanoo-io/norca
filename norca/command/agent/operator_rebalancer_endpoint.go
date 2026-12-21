// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"net/http"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// OperatorRebalancerStatus returns the status of the rebalancer of the
// region, answered by the leader. It does not block.
//
//	GET /v1/operator/rebalancer
func (s *HTTPServer) OperatorRebalancerStatus(resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	if req.Method != http.MethodGet {
		return nil, CodedError(405, ErrInvalidMethod)
	}

	var args structs.RebalancerStatusRequest
	if done := s.parse(resp, req, &args.Region, &args.QueryOptions); done {
		return nil, nil
	}

	var reply structs.RebalancerStatusResponse
	if err := s.agent.RPC("Operator.RebalancerStatus", &args, &reply); err != nil {
		return nil, err
	}
	setMeta(resp, &reply.QueryMeta)
	return reply.Status, nil
}

// OperatorRebalancerMove moves the work off a node by hand, or simulates the
// move. A refusal is a result, not an error.
//
//	PUT /v1/operator/rebalancer/move
func (s *HTTPServer) OperatorRebalancerMove(resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	if req.Method != http.MethodPost && req.Method != http.MethodPut {
		return nil, CodedError(405, ErrInvalidMethod)
	}

	var args structs.RebalancerMoveRequest
	if err := decodeBody(req, &args); err != nil {
		return nil, CodedError(400, err.Error())
	}
	s.parseWriteRequest(req, &args.WriteRequest)

	var reply structs.RebalancerMoveResponse
	if err := s.agent.RPC("Operator.RebalancerMove", &args, &reply); err != nil {
		return nil, err
	}
	setIndex(resp, reply.Index)
	return reply.Result, nil
}
