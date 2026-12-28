// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/require"
)

func TestHTTP_CSIEndpointPlugin(t *testing.T) {
	ci.Parallel(t)
	httpTest(t, nil, func(s *TestAgent) {
		server := s.Agent.Server()
		cleanup := state.CreateTestCSIPlugin(server.State(), "foo")
		defer cleanup()

		body := bytes.NewBuffer(nil)
		req, err := http.NewRequest(http.MethodGet, "/v1/plugin/csi/foo", body)
		require.NoError(t, err)

		resp := httptest.NewRecorder()
		obj, err := s.Server.CSIPluginSpecificRequest(resp, req)
		require.NoError(t, err)
		require.Equal(t, 200, resp.Code)

		out, ok := obj.(*structs.CSIPlugin)
		require.True(t, ok)

		// ControllersExpected is 0 because this plugin was created without a job,
		// which sets expected
		require.Equal(t, 0, out.ControllersExpected)
		require.Equal(t, 1, out.ControllersHealthy)
		require.Len(t, out.Controllers, 1)

		require.Equal(t, 0, out.NodesExpected)
		require.Equal(t, 2, out.NodesHealthy)
		require.Len(t, out.Nodes, 2)
	})
}

func TestHTTP_CSIParseSecrets(t *testing.T) {
	ci.Parallel(t)
	testCases := []struct {
		val    string
		expect structs.CSISecrets
	}{
		{"", nil},
		{",", nil},
		{"one=", structs.CSISecrets{"one": ""}},
		{"one=value_one,", structs.CSISecrets{"one": "value_one"}},
		{"one=value_one,one=overwrite", structs.CSISecrets{"one": "overwrite"}},
		{"one=value_one,two=value_two", structs.CSISecrets{"one": "value_one", "two": "value_two"}},
		{"one=value_one=two,two=value_two", structs.CSISecrets{"one": "value_one=two", "two": "value_two"}},
		{"one%3D%2C=a%2Cb%25+c", structs.CSISecrets{"one=,": "a,b%+c"}},
	}
	for _, tc := range testCases {
		req := httptest.NewRequest(http.MethodGet, "/v1/volumes/snapshot", nil)
		req.Header.Add("X-Nomad-CSI-Secrets", tc.val)
		secrets, err := parseCSISecrets(req)
		must.NoError(t, err, must.Sprint(tc.val))
		must.Eq(t, tc.expect, secrets, must.Sprint(tc.val))
	}

	// What is not a pair is refused and not left out, and the error does not
	// repeat what may be a part of a secret.
	for _, val := range []string{"hidden", "one=a,hidden", "=hidden", "one=hidden%", "hidden%2=a"} {
		req := httptest.NewRequest(http.MethodGet, "/v1/volumes/snapshot", nil)
		req.Header.Add("X-Nomad-CSI-Secrets", val)
		_, err := parseCSISecrets(req)
		var coded HTTPCodedError
		must.True(t, errors.As(err, &coded), must.Sprint(val))
		must.Eq(t, http.StatusBadRequest, coded.Code())
		must.StrNotContains(t, err.Error(), "hidden")
	}
}

// The secrets that the Go client sends reach the agent as they are.
func TestHTTP_CSISecrets_FromClient(t *testing.T) {
	ci.Parallel(t)

	secrets := api.CSISecrets{"password": "a,b=c%2C d+\"\u00e4\n", "key=1,2": "x", "empty": ""}
	opts := &api.QueryOptions{}
	opts.SetHeadersFromCSISecrets(secrets)
	req := httptest.NewRequest(http.MethodGet, "/v1/volumes/snapshot", nil)
	for name, value := range opts.Headers {
		req.Header.Set(name, value)
	}
	got, err := parseCSISecrets(req)
	must.NoError(t, err)
	must.Eq(t, structs.CSISecrets(secrets), got)
}

func TestHTTP_CSIEndpointRegisterVolume(t *testing.T) {
	ci.Parallel(t)
	httpTest(t, nil, func(s *TestAgent) {
		server := s.Agent.Server()
		cleanup := state.CreateTestCSIPluginNodeOnly(server.State(), "foo")
		defer cleanup()

		args := structs.CSIVolumeRegisterRequest{
			Volumes: []*structs.CSIVolume{{
				ID:       "bar",
				PluginID: "foo",
				RequestedCapabilities: []*structs.CSIVolumeCapability{{
					AccessMode:     structs.CSIVolumeAccessModeMultiNodeSingleWriter,
					AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
				}},
			}},
		}
		body := encodeReq(args)
		req, err := http.NewRequest(http.MethodPut, "/v1/volumes", body)
		require.NoError(t, err)
		resp := httptest.NewRecorder()
		_, err = s.Server.CSIVolumesRequest(resp, req)
		require.NoError(t, err, "put error")

		req, err = http.NewRequest(http.MethodGet, "/v1/volume/csi/bar", nil)
		require.NoError(t, err)
		resp = httptest.NewRecorder()
		raw, err := s.Server.CSIVolumeSpecificRequest(resp, req)
		require.NoError(t, err, "get error")
		out, ok := raw.(*structs.CSIVolume)
		require.True(t, ok)
		require.Equal(t, 1, out.ControllersHealthy)
		require.Equal(t, 2, out.NodesHealthy)

		req, err = http.NewRequest(http.MethodDelete, "/v1/volume/csi/bar/detach", nil)
		require.NoError(t, err)
		resp = httptest.NewRecorder()
		_, err = s.Server.CSIVolumeSpecificRequest(resp, req)
		require.Equal(t, CodedError(400, "detach requires node ID"), err)
	})
}

func TestHTTP_CSIEndpointCreateVolume(t *testing.T) {
	ci.Parallel(t)
	httpTest(t, nil, func(s *TestAgent) {
		server := s.Agent.Server()
		cleanup := state.CreateTestCSIPlugin(server.State(), "foo")
		defer cleanup()

		args := structs.CSIVolumeCreateRequest{
			Volumes: []*structs.CSIVolume{{
				ID:       "baz",
				PluginID: "foo",
				RequestedCapabilities: []*structs.CSIVolumeCapability{{
					AccessMode:     structs.CSIVolumeAccessModeMultiNodeSingleWriter,
					AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
				}},
			}},
		}
		body := encodeReq(args)
		req, err := http.NewRequest(http.MethodPut, "/v1/volumes/create", body)
		require.NoError(t, err)
		resp := httptest.NewRecorder()
		_, err = s.Server.CSIVolumesRequest(resp, req)
		require.Error(t, err, "controller validate volume: No path to node")

		req, err = http.NewRequest(http.MethodDelete, "/v1/volume/csi/baz", nil)
		require.NoError(t, err)
		resp = httptest.NewRecorder()
		_, err = s.Server.CSIVolumeSpecificRequest(resp, req)
		require.Error(t, err, "volume not found: baz")
	})
}

func TestHTTP_CSIEndpointSnapshot(t *testing.T) {
	ci.Parallel(t)
	httpTest(t, nil, func(s *TestAgent) {
		server := s.Agent.Server()
		cleanup := state.CreateTestCSIPlugin(server.State(), "foo")
		defer cleanup()

		args := &api.CSISnapshotCreateRequest{
			Snapshots: []*api.CSISnapshot{{
				Name:           "snap-*",
				PluginID:       "foo",
				SourceVolumeID: "bar",
			}},
		}
		body := encodeReq(args)
		req, err := http.NewRequest(http.MethodPut, "/v1/volumes/snapshot", body)
		require.NoError(t, err)
		resp := httptest.NewRecorder()
		_, err = s.Server.CSISnapshotsRequest(resp, req)
		require.Error(t, err, "no such volume: bar")
	})
}
