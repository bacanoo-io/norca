// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"maps"
	"net/http"
	"strings"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func (s *HTTPServer) ScalingPoliciesRequest(resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	switch req.Method {
	case http.MethodGet:
		return s.scalingPoliciesListRequest(resp, req)
	default:
		return nil, CodedError(405, ErrInvalidMethod)
	}
}

func (s *HTTPServer) scalingPoliciesListRequest(resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	args := structs.ScalingPolicyListRequest{}
	if s.parse(resp, req, &args.Region, &args.QueryOptions) {
		return nil, nil
	}
	if job := req.URL.Query().Get("job"); job != "" {
		args.Job = job
	}
	if tpe := req.URL.Query().Get("type"); tpe != "" {
		args.Type = tpe
	}
	if engine := req.URL.Query().Get("engine"); engine != "" {
		args.Engine = engine
	}

	var out structs.ScalingPolicyListResponse
	if err := s.agent.RPC("Scaling.ListPolicies", &args, &out); err != nil {
		return nil, err
	}

	setMeta(resp, &out.QueryMeta)
	if out.Policies == nil {
		out.Policies = make([]*structs.ScalingPolicyListStub, 0)
	}
	return out.Policies, nil
}

func (s *HTTPServer) ScalingPolicySpecificRequest(resp http.ResponseWriter, req *http.Request) (interface{}, error) {
	path := escapedPath(req, "/v1/scaling/policy/")
	return s.scalingPolicyCRUD(resp, req, path)
}

func (s *HTTPServer) scalingPolicyCRUD(resp http.ResponseWriter, req *http.Request,
	policyPath string) (interface{}, error) {
	if req.Method != http.MethodGet {
		return nil, CodedError(405, ErrInvalidMethod)
	}
	// /v1/scaling/policy/<id>/status is the last evaluation of the policy.
	if id, ok := strings.CutSuffix(policyPath, "/status"); ok {
		return s.scalingPolicyStatusQuery(resp, req, unescapePath(id))
	}
	return s.scalingPolicyQuery(resp, req, unescapePath(policyPath))
}

// scalingPolicyStatusQuery returns the last evaluation of a policy by the
// built-in autoscaler; null for a policy that has none.
func (s *HTTPServer) scalingPolicyStatusQuery(resp http.ResponseWriter, req *http.Request,
	policyID string) (interface{}, error) {
	args := structs.ScalingPolicySpecificRequest{
		ID: policyID,
	}
	if s.parse(resp, req, &args.Region, &args.QueryOptions) {
		return nil, nil
	}

	var out structs.ScalingPolicyStatusResponse
	if err := s.agent.RPC("Scaling.GetPolicyStatus", &args, &out); err != nil {
		return nil, err
	}

	setMeta(resp, &out.QueryMeta)
	return out.Status, nil
}

func (s *HTTPServer) scalingPolicyQuery(resp http.ResponseWriter, req *http.Request,
	policyID string) (interface{}, error) {
	args := structs.ScalingPolicySpecificRequest{
		ID: policyID,
	}
	if s.parse(resp, req, &args.Region, &args.QueryOptions) {
		return nil, nil
	}

	var out structs.SingleScalingPolicyResponse
	if err := s.agent.RPC("Scaling.GetPolicy", &args, &out); err != nil {
		return nil, err
	}

	setMeta(resp, &out.QueryMeta)
	if out.Policy == nil {
		return nil, CodedError(404, "policy not found")
	}

	return out.Policy, nil
}

func ApiScalingPolicyToStructs(count int, ap *api.ScalingPolicy) *structs.ScalingPolicy {
	p := structs.ScalingPolicy{
		Type:   ap.Type,
		Engine: ap.Engine,
		Policy: ap.Policy,
		Target: map[string]string{},

		EvaluationInterval:    ap.EvaluationInterval,
		Cooldown:              ap.Cooldown,
		CooldownOnScaleUp:     ap.CooldownOnScaleUp,
		OnCheckError:          ap.OnCheckError,
		ScaleDuringDeployment: ap.ScaleDuringDeployment,
	}
	for _, c := range ap.Checks {
		if c == nil {
			continue
		}
		p.Checks = append(p.Checks, &structs.ScalingCheck{
			Name:              c.Name,
			Source:            c.Source,
			Metric:            c.Metric,
			Query:             c.Query,
			QueryWindow:       c.QueryWindow,
			QueryWindowOffset: c.QueryWindowOffset,
			QueryInstant:      c.QueryInstant,
			QueryMaxAge:       c.QueryMaxAge,
			MetricScope:       c.MetricScope,
			Group:             c.Group,
			Strategy:          c.Strategy,
			StrategyConfig:    maps.Clone(c.StrategyConfig),
			OnError:           c.OnError,
		})
	}
	if ap.Enabled != nil {
		p.Enabled = *ap.Enabled
	} else {
		p.Enabled = true
	}
	if ap.Max != nil {
		p.Max = *ap.Max
	} else {
		// catch this in Validate
		p.Max = -1
	}
	if ap.Min != nil {
		p.Min = *ap.Min
	} else {
		p.Min = int64(count)
	}
	return &p
}
