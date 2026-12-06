// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"fmt"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"
	"github.com/bacanoo-io/norca/rigger/host"
)

// riggerServiceInspector returns the service inspector of one engine
// (host.ServiceInspector): the inspector of the rigger program, which
// decodes the services of a job from its specification and caches what it
// reads for the engine's lifetime, over the endpoints of this server with
// the caller's token instead of the HTTP API. An engine of the server is made
// for one operation, so the cache does not outlive the plan it serves.
func riggerServiceInspector(h *riggerHosts) host.ServiceInspector {
	return norcaapi.NewServiceInspectorFrom(riggerServiceSource{h})
}

// riggerServiceSource is norcaapi.ServiceSource over the service
// registration and release endpoints: the ACL checks of the token and the
// forwarding to the leader hold as they do over HTTP.
type riggerServiceSource struct{ h *riggerHosts }

var _ norcaapi.ServiceSource = riggerServiceSource{}

func (s riggerServiceSource) ServiceJobIDs(_ context.Context, namespace, name string) ([]string, error) {
	var resp structs.ServiceRegistrationByNameResponse

	err := s.h.srv.RPC(structs.ServiceRegistrationGetServiceRPCMethod, &structs.ServiceRegistrationByNameRequest{
		ServiceName: name, QueryOptions: s.h.query(namespace),
	}, &resp)
	if err != nil {
		return nil, notFoundErr(err)
	}

	ids := make([]string, 0, len(resp.Services))
	for _, reg := range resp.Services {
		if reg != nil {
			ids = append(ids, reg.JobID)
		}
	}

	return ids, nil
}

func (s riggerServiceSource) Releases(_ context.Context, namespace string) ([]*api.Release, error) {
	var resp structs.ReleaseListResponse
	if err := s.h.srv.RPC("Release.List", &structs.ReleaseListRequest{QueryOptions: s.h.query(namespace)}, &resp); err != nil {
		return nil, notFoundErr(err)
	}

	rels, err := asAPI[[]*api.Release](resp.Releases)
	if err != nil {
		return nil, err
	}

	return *rels, nil
}

func (s riggerServiceSource) Revision(_ context.Context, namespace, name string, n uint64) (*api.ReleaseRevision, error) {
	var resp structs.SingleReleaseRevisionResponse

	err := s.h.srv.RPC("Release.GetRevision", &structs.ReleaseRevisionRequest{
		Name: name, Revision: n, QueryOptions: s.h.query(namespace),
	}, &resp)
	if err != nil {
		return nil, notFoundErr(err)
	}

	if resp.Revision == nil {
		return nil, fmt.Errorf("%w: revision %d of %s/%s", host.ErrNotFound, n, namespace, name)
	}

	return asAPI[api.ReleaseRevision](resp.Revision)
}
