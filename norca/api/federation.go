// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// federationPackageMaxBytes is the largest package envelope the federation
// holds; Package refuses an answer beyond it.
const federationPackageMaxBytes = 8 << 20

// Federation is used to publish and read the configuration package of the
// federation of regions.
type Federation struct {
	client *Client
}

// Federation returns a handle on the federation endpoints.
func (c *Client) Federation() *Federation {
	return &Federation{client: c}
}

// FederationPointer names the package version a federation runs: the object
// in the object store of the packages and its digest. Pointers are ordered
// by (Epoch, Version); the epoch rises by one whenever the origin moves.
type FederationPointer struct {
	Epoch   uint64 `json:"epoch"`
	Version uint64 `json:"version"`

	// Digest is "sha256:" and 64 lowercase hex digits.
	Digest string `json:"digest"`

	// Object is the name of the package object, "<epoch>.<version>-<digest>".
	Object string `json:"object"`
}

// FederationPair is an (Epoch, Version) pair: the position of a package
// version in the order of the pointers.
type FederationPair struct {
	Epoch   uint64 `json:"epoch"`
	Version uint64 `json:"version"`
}

// FederationHistoryEntry says who signed a version, the message of its
// publish (may be empty) and when it was published. Signer is the key IDs of
// the signers, sorted and joined by commas.
type FederationHistoryEntry struct {
	Signer  string    `json:"signer"`
	Message string    `json:"message"`
	Time    time.Time `json:"time"`
}

// FederationHistoryItem is a history entry with the pair of its version.
type FederationHistoryItem struct {
	Pair FederationPair
	FederationHistoryEntry
}

// FederationPublishRequest publishes a package: the envelope, the pair it is
// signed for, the digest of its stack, the PEM public keys of the signers and
// the message of the history entry. The envelope travels as base64 in the
// JSON body.
type FederationPublishRequest struct {
	Package    []byte
	Epoch      uint64
	Version    uint64
	Digest     string
	PublicKeys []string
	Message    string
}

// FederationPublishResponse answers a publish: the pointer it wrote and the
// warnings (a failed history write, for one).
type FederationPublishResponse struct {
	Pointer  FederationPointer
	Warnings []string
}

// FederationCurrent is the state of the federation in a region: the region
// and the origin, the regions of the federation, the pointer (nil when there
// is none or it does not validate), the pair the next publish takes (the zero
// pair when it would overflow, with a warning: no version can be published),
// whether the region is a mirror, the lineage of its copy of the config (""
// while it holds none), and the warnings. The lineage is the id of the
// config: a package is signed for its pair and that lineage, as the pairs
// start again in a config made fresh.
type FederationCurrent struct {
	Region   string
	Origin   string
	Regions  []string
	Pointer  *FederationPointer
	Next     FederationPair
	Mirror   bool
	Lineage  string
	Warnings []string
}

// FederationOriginCheck answers an origin check: the region, its pointer (nil
// when none), whether it is a mirror, the lineage of its copy of the config
// ("" while it holds none), and the warnings (a value on the key current
// that is no pointer, a next pair that would overflow).
type FederationOriginCheck struct {
	Region   string
	Pointer  *FederationPointer
	Mirror   bool
	Lineage  string
	Warnings []string
}

// Publish publishes a package as the next version of the federation. It
// needs federation publish, and the region of the request must be the origin.
func (f *Federation) Publish(req *FederationPublishRequest, q *WriteOptions) (*FederationPublishResponse, *WriteMeta, error) {
	var out FederationPublishResponse
	wm, err := f.client.put("/v1/federation/package", req, &out, q)
	if err != nil {
		return nil, nil, err
	}
	return &out, wm, nil
}

// Current returns the pointer, the origin and the regions of the federation
// as the region of the request holds them.
func (f *Federation) Current(q *QueryOptions) (*FederationCurrent, *QueryMeta, error) {
	var out FederationCurrent
	qm, err := f.client.query("/v1/federation/current", &out, q)
	if err != nil {
		return nil, nil, err
	}
	return &out, qm, nil
}

// History returns the published versions, newest first.
func (f *Federation) History(q *QueryOptions) ([]*FederationHistoryItem, *QueryMeta, error) {
	var out []*FederationHistoryItem
	qm, err := f.client.query("/v1/federation/history", &out, q)
	if err != nil {
		return nil, nil, err
	}
	return out, qm, nil
}

// Package returns the envelope of the package object of the given name,
// "<epoch>.<version>-<digest>".
func (f *Federation) Package(name string, q *QueryOptions) ([]byte, *QueryMeta, error) {
	r, err := f.client.newRequest("GET", "/v1/federation/package/"+url.PathEscape(name))
	if err != nil {
		return nil, nil, err
	}
	r.setQueryOptions(q)
	// The status is checked here, as requireOK checks it, so that the body
	// is closed where the linter sees it; it may be closed twice.
	rtt, resp, err := f.client.doRequest(r)
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, newUnexpectedResponseError(fromHTTPResponse(resp), withExpectedStatuses([]int{http.StatusOK}))
	}

	qm := &QueryMeta{}
	parseQueryMeta(resp, qm)
	qm.RequestTime = rtt

	data, err := io.ReadAll(io.LimitReader(resp.Body, federationPackageMaxBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(data) > federationPackageMaxBytes {
		return nil, nil, fmt.Errorf("federation package %s is larger than %d bytes", name, federationPackageMaxBytes)
	}
	return data, qm, nil
}

// OriginCheck asks the region of the request whether it may become the
// origin: it returns the pointer of the region and whether it is a mirror. It
// needs federation publish.
func (f *Federation) OriginCheck(q *WriteOptions) (*FederationOriginCheck, *WriteMeta, error) {
	var out FederationOriginCheck
	wm, err := f.client.post("/v1/federation/origin/check", nil, &out, q)
	if err != nil {
		return nil, nil, err
	}
	return &out, wm, nil
}
