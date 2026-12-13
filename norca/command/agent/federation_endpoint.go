// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"errors"
	"net/http"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// federationPublishMaxBody is the largest body of PUT
	// /v1/federation/package: a package envelope of fedpackage.MaxBytes
	// (8 MiB) as base64 (a third more) in the JSON of the request, with room
	// for the keys and the message.
	federationPublishMaxBody = 12 << 20

	federationPackagePath = "/v1/federation/package/"
)

// federationPublishBody is the JSON body of a publish. The region and the
// token of the request come from the query and the headers only.
type federationPublishBody struct {
	Package    []byte
	Epoch      uint64
	Version    uint64
	Digest     string
	PublicKeys []string
	Message    string
}

// FederationPublishRequest handles PUT /v1/federation/package, which
// publishes a configuration package as the next version of the federation.
// The raw body is bounded by federationPublishMaxBody before it is read; a
// larger one is answered with 413.
func (s *HTTPServer) FederationPublishRequest(resp http.ResponseWriter, req *http.Request) (any, error) {
	if req.Method != http.MethodPut {
		return nil, CodedError(http.StatusMethodNotAllowed, ErrInvalidMethod)
	}
	tooLarge := CodedError(http.StatusRequestEntityTooLarge, "the package request is larger than 12MiB")
	if req.ContentLength > federationPublishMaxBody {
		return nil, tooLarge
	}
	if req.Body != nil && req.Body != http.NoBody {
		req.Body = http.MaxBytesReader(resp, req.Body, federationPublishMaxBody)
	}

	var body federationPublishBody
	if err := decodeBody(req, &body); err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			return nil, tooLarge
		}
		return nil, CodedError(http.StatusBadRequest, err.Error())
	}

	args := structs.FederationPublishRequest{
		Package:    body.Package,
		Epoch:      body.Epoch,
		Version:    body.Version,
		Digest:     body.Digest,
		PublicKeys: body.PublicKeys,
		Message:    body.Message,
	}
	s.parseWriteRequest(req, &args.WriteRequest)

	var out structs.FederationPublishResponse
	if err := s.agent.RPC("Federation.Publish", &args, &out); err != nil {
		return nil, err
	}
	setIndex(resp, out.Index)
	if out.Warnings == nil {
		out.Warnings = []string{}
	}
	return &struct {
		Pointer  structs.FederationPointer
		Warnings []string
	}{out.Pointer, out.Warnings}, nil
}

// FederationCurrentRequest handles GET /v1/federation/current.
func (s *HTTPServer) FederationCurrentRequest(resp http.ResponseWriter, req *http.Request) (any, error) {
	if req.Method != http.MethodGet {
		return nil, CodedError(http.StatusMethodNotAllowed, ErrInvalidMethod)
	}
	args := structs.FederationCurrentRequest{}
	if s.parse(resp, req, &args.Region, &args.QueryOptions) {
		return nil, nil
	}

	var out structs.FederationCurrentResponse
	if err := s.agent.RPC("Federation.Current", &args, &out); err != nil {
		return nil, err
	}
	setMeta(resp, &out.QueryMeta)
	if out.Regions == nil {
		out.Regions = []string{}
	}
	if out.Warnings == nil {
		out.Warnings = []string{}
	}
	return &struct {
		Region   string
		Origin   string
		Regions  []string
		Pointer  *structs.FederationPointer
		Next     structs.FederationPair
		Mirror   bool
		Lineage  string
		Warnings []string
	}{out.Region, out.Origin, out.Regions, out.Pointer, out.Next, out.Mirror, out.Lineage, out.Warnings}, nil
}

// FederationHistoryRequest handles GET /v1/federation/history.
func (s *HTTPServer) FederationHistoryRequest(resp http.ResponseWriter, req *http.Request) (any, error) {
	if req.Method != http.MethodGet {
		return nil, CodedError(http.StatusMethodNotAllowed, ErrInvalidMethod)
	}
	args := structs.FederationHistoryRequest{}
	if s.parse(resp, req, &args.Region, &args.QueryOptions) {
		return nil, nil
	}

	var out structs.FederationHistoryResponse
	if err := s.agent.RPC("Federation.History", &args, &out); err != nil {
		return nil, err
	}
	setMeta(resp, &out.QueryMeta)
	if out.Items == nil {
		out.Items = []structs.FederationHistoryItem{}
	}
	return out.Items, nil
}

// FederationPackageRequest handles GET /v1/federation/package/<name>: the
// envelope of the package as application/octet-stream. A name that is not
// "<epoch>.<version>-<digest>" is answered with 400.
func (s *HTTPServer) FederationPackageRequest(resp http.ResponseWriter, req *http.Request) ([]byte, error) {
	if req.Method != http.MethodGet {
		return nil, CodedError(http.StatusMethodNotAllowed, ErrInvalidMethod)
	}
	name := strings.TrimPrefix(req.URL.Path, federationPackagePath)
	if _, _, _, err := structs.ParseFederationObjectName(name); err != nil {
		return nil, CodedError(http.StatusBadRequest, "invalid federation object name: "+err.Error())
	}
	args := structs.FederationPackageRequest{Name: name}
	if s.parse(resp, req, &args.Region, &args.QueryOptions) {
		return nil, nil
	}

	var out structs.FederationPackageResponse
	if err := s.agent.RPC("Federation.Package", &args, &out); err != nil {
		return nil, err
	}
	setMeta(resp, &out.QueryMeta)
	resp.Header().Set("Content-Type", "application/octet-stream")
	return out.Package, nil
}

// FederationOriginCheckRequest handles POST /v1/federation/origin/check: it
// asks the region whether it may become the origin.
func (s *HTTPServer) FederationOriginCheckRequest(resp http.ResponseWriter, req *http.Request) (any, error) {
	if req.Method != http.MethodPost && req.Method != http.MethodPut {
		return nil, CodedError(http.StatusMethodNotAllowed, ErrInvalidMethod)
	}
	args := structs.FederationOriginCheckRequest{}
	if s.parse(resp, req, &args.Region, &args.QueryOptions) {
		return nil, nil
	}

	var out structs.FederationOriginCheckResponse
	if err := s.agent.RPC("Federation.OriginCheck", &args, &out); err != nil {
		return nil, err
	}
	setMeta(resp, &out.QueryMeta)
	if out.Warnings == nil {
		out.Warnings = []string{}
	}
	return &struct {
		Region   string
		Pointer  *structs.FederationPointer
		Mirror   bool
		Lineage  string
		Warnings []string
	}{out.Region, out.Pointer, out.Mirror, out.Lineage, out.Warnings}, nil
}
