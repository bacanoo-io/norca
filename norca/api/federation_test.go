// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

// federationTestClient returns a client of a server that answers every
// request with handler.
func federationTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	conf := DefaultConfig()
	conf.Address = srv.URL
	client, err := NewClient(conf)
	must.NoError(t, err)
	return client
}

func TestFederation_Publish(t *testing.T) {
	testutil.Parallel(t)

	envelope := []byte("\x00\x01 envelope \xff")
	client := federationTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		must.Eq(t, http.MethodPut, r.Method)
		must.Eq(t, "/v1/federation/package", r.URL.Path)
		must.Eq(t, "eu", r.URL.Query().Get("region"))
		must.Eq(t, "secret", r.Header.Get("X-Nomad-Token"))

		var got FederationPublishRequest
		must.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		must.True(t, bytes.Equal(envelope, got.Package))
		must.Eq(t, uint64(1), got.Epoch)
		must.Eq(t, uint64(2), got.Version)
		must.Eq(t, "sha256:d", got.Digest)
		must.Eq(t, []string{"pem"}, got.PublicKeys)
		must.Eq(t, "msg", got.Message)

		w.Header().Set("X-Nomad-Index", "7")
		_, _ = io.WriteString(w, `{"Pointer":{"epoch":1,"version":2,"digest":"sha256:d","object":"1.2-sha256:d"},"Warnings":["w"]}`)
	})

	out, wm, err := client.Federation().Publish(&FederationPublishRequest{
		Package: envelope, Epoch: 1, Version: 2, Digest: "sha256:d", PublicKeys: []string{"pem"}, Message: "msg",
	}, &WriteOptions{Region: "eu", AuthToken: "secret"})
	must.NoError(t, err)
	must.Eq(t, FederationPointer{Epoch: 1, Version: 2, Digest: "sha256:d", Object: "1.2-sha256:d"}, out.Pointer)
	must.Eq(t, []string{"w"}, out.Warnings)
	must.Eq(t, uint64(7), wm.LastIndex)
}

func TestFederation_Reads(t *testing.T) {
	testutil.Parallel(t)

	when := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	client := federationTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		must.Eq(t, "secret", r.Header.Get("X-Nomad-Token"))
		switch r.URL.Path {
		case "/v1/federation/current":
			must.Eq(t, http.MethodGet, r.Method)
			_, _ = io.WriteString(w, `{"Region":"eu","Origin":"eu","Regions":["eu","us"],`+
				`"Pointer":{"epoch":1,"version":3,"digest":"sha256:d","object":"1.3-sha256:d"},`+
				`"Next":{"epoch":1,"version":4},"Mirror":false,"Warnings":[]}`)
		case "/v1/federation/history":
			must.Eq(t, http.MethodGet, r.Method)
			_, _ = io.WriteString(w, `[{"Pair":{"epoch":1,"version":3},"signer":"sha256:k","message":"m","time":"`+
				when.Format(time.RFC3339)+`"}]`)
		case "/v1/federation/origin/check":
			must.Eq(t, http.MethodPost, r.Method)
			_, _ = io.WriteString(w, `{"Region":"us","Pointer":null,"Mirror":true,"Warnings":["w"]}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	f := client.Federation()

	current, _, err := f.Current(&QueryOptions{AuthToken: "secret"})
	must.NoError(t, err)
	must.Eq(t, "eu", current.Origin)
	must.Eq(t, []string{"eu", "us"}, current.Regions)
	must.NotNil(t, current.Pointer)
	must.Eq(t, uint64(3), current.Pointer.Version)
	must.Eq(t, FederationPair{Epoch: 1, Version: 4}, current.Next)

	history, _, err := f.History(&QueryOptions{AuthToken: "secret"})
	must.NoError(t, err)
	must.Len(t, 1, history)
	must.Eq(t, FederationPair{Epoch: 1, Version: 3}, history[0].Pair)
	must.Eq(t, "sha256:k", history[0].Signer)
	must.Eq(t, "m", history[0].Message)
	must.True(t, history[0].Time.Equal(when))

	check, _, err := f.OriginCheck(&WriteOptions{AuthToken: "secret"})
	must.NoError(t, err)
	must.Eq(t, "us", check.Region)
	must.Nil(t, check.Pointer)
	must.True(t, check.Mirror)
	must.Eq(t, []string{"w"}, check.Warnings)
}

func TestFederation_Package(t *testing.T) {
	testutil.Parallel(t)

	const name = "1.2-sha256:0000000000000000000000000000000000000000000000000000000000000000"
	envelope := []byte("\x1f\x8b raw \x00 bytes")
	client := federationTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		must.Eq(t, http.MethodGet, r.Method)
		must.Eq(t, "/v1/federation/package/"+name, r.URL.Path)
		if r.URL.Query().Get("region") == "bad" {
			http.Error(w, "invalid federation object name", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(envelope)
	})
	f := client.Federation()

	data, qm, err := f.Package(name, nil)
	must.NoError(t, err)
	must.True(t, bytes.Equal(envelope, data))
	must.NotNil(t, qm)

	_, _, err = f.Package(name, &QueryOptions{Region: "bad"})
	must.ErrorContains(t, err, "invalid federation object name")
	// A status other than 200 is the error requireOK gives.
	var unexpected UnexpectedResponseError
	must.True(t, errors.As(err, &unexpected))
	must.Eq(t, http.StatusBadRequest, unexpected.StatusCode())
	must.Eq(t, []int{http.StatusOK}, unexpected.ExpectedStatuses())
}

func TestFederation_PackageTooLarge(t *testing.T) {
	testutil.Parallel(t)

	client := federationTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, federationPackageMaxBytes+1))
	})
	_, _, err := client.Federation().Package("1.1-sha256:x", nil)
	must.ErrorContains(t, err, "larger than")
}
