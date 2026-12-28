// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

func TestCSIVolumes_List(t *testing.T) {
	testutil.Parallel(t)

	c, s, _ := makeACLClient(t, nil, nil)
	defer s.Stop()

	vols, _, err := c.CSIVolumes().List(nil)
	must.NoError(t, err)
	must.SliceEmpty(t, vols)
}

func TestCSIVolumes_Requests(t *testing.T) {
	testutil.Parallel(t)

	c, requests := recordingServer(t, `{"Volumes":[],"Snapshots":[]}`)
	v := c.CSIVolumes()
	page := &QueryOptions{PerPage: 5, NextToken: "n"}

	_, _, err := v.Info("vol/1", nil)
	must.NoError(t, err)
	_, err = v.Register(&CSIVolume{ID: "vol"}, nil)
	must.NoError(t, err)
	_, _, err = v.Create(&CSIVolume{ID: "vol"}, nil)
	must.NoError(t, err)
	must.NoError(t, v.Deregister("vol", true, nil))
	must.NoError(t, v.DeleteOpts(&CSIVolumeDeleteRequest{ExternalVolumeID: "vol"}, nil))
	must.NoError(t, v.Detach("vol", "n&force=true", nil))
	_, _, err = v.ListExternal("p", nil)
	must.NoError(t, err)
	_, _, err = v.ListExternal("p", page)
	must.NoError(t, err)
	_, _, err = v.ListSnapshots("p", "", nil)
	must.NoError(t, err)
	_, _, err = v.ListSnapshots("p", "", page)
	must.NoError(t, err)
	must.NoError(t, v.DeleteSnapshot(&CSISnapshot{ID: "s", PluginID: "p"}, nil))
	must.Eq(t, []string{
		"GET /v1/volume/csi/vol%2F1",
		"PUT /v1/volume/csi/vol",
		"PUT /v1/volume/csi/vol/create",
		"DELETE /v1/volume/csi/vol?force=true",
		"DELETE /v1/volume/csi/vol/delete",
		"DELETE /v1/volume/csi/vol/detach?node=n%26force%3Dtrue",
		"GET /v1/volumes/external?plugin_id=p",
		"GET /v1/volumes/external?next_token=n&per_page=5&plugin_id=p",
		"GET /v1/volumes/snapshot?plugin_id=p",
		"GET /v1/volumes/snapshot?next_token=n&per_page=5&plugin_id=p",
		"DELETE /v1/volumes/snapshot?plugin_id=p&snapshot_id=s",
	}, requests())
}

// The volumes of a plugin are not those whose ID begins with its ID.
func TestCSIVolumes_PluginList(t *testing.T) {
	testutil.Parallel(t)

	c, requests := recordingServer(t, `[]`)
	_, _, err := c.CSIVolumes().PluginList("p")
	must.NoError(t, err)
	must.Eq(t, []string{"GET /v1/volumes?plugin_id=p&type=csi"}, requests())
}

func TestCSIVolumes_ListSnapshots_Secrets(t *testing.T) {
	testutil.Parallel(t)

	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get(csiSecretsHeader)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	conf := DefaultConfig()
	conf.Address = srv.URL
	c, err := NewClient(conf)
	must.NoError(t, err)

	_, _, err = c.CSIVolumes().ListSnapshots("p", "user=test", nil)
	must.NoError(t, err)
	must.Eq(t, "user=test", <-got)
}

// The separators of the header are escaped in the names and the values, so
// that the agent gets each secret as it is.
func TestCSISecrets_Header(t *testing.T) {
	testutil.Parallel(t)

	for want, secrets := range map[string]CSISecrets{
		"":                         nil,
		"user=test":                {"user": "test"},
		"b64=dGVzdA==":             {"b64": "dGVzdA=="},
		"pass=a%2Cb%25%2C%20x=y+z": {"pass": "a,b%, x=y+z"},
		"a%3Db%2Cc=line%0A":        {"a=b,c": "line\n"},
	} {
		must.Eq(t, want, secrets.header())
	}
}

// The secrets are not in the text of a volume, of a request or of an error.
func TestCSISecrets_Hidden(t *testing.T) {
	testutil.Parallel(t)

	secrets := CSISecrets{"password": "hunter2"}
	for _, v := range []any{
		secrets, &CSIVolume{Secrets: secrets}, CSISnapshot{Secrets: secrets},
	} {
		for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
			must.StrNotContains(t, fmt.Sprintf(format, v), "hunter2")
		}
	}
	must.StrContains(t, secrets.String(), "password")

	// What is sent has them.
	body, err := json.Marshal(CSIVolume{Secrets: secrets})
	must.NoError(t, err)
	must.StrContains(t, string(body), "hunter2")
}
