// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// The cas option of a kind write reaches the server: a kind that exists
// can't be written with cas=0, nor with another modify index.
func TestHTTP_ObjectKind_CAS(t *testing.T) {
	ci.Parallel(t)
	httpTest(t, nil, func(s *TestAgent) {
		kinds := s.Client().ObjectKinds()
		kind := &api.ObjectKind{
			Group:      "db.example.com",
			Kind:       "PostgresCluster",
			Namespaced: true,
			Schema:     testObjectSchema,
		}

		created, _, err := kinds.Register(kind, &api.ObjectWriteOptions{CAS: api.CASIndex(0)}, nil)
		must.NoError(t, err)

		// cas=0: the kind must not exist
		_, _, err = kinds.Register(kind, &api.ObjectWriteOptions{CAS: api.CASIndex(0)}, nil)
		must.Error(t, err)
		must.True(t, errors.Is(err, api.ErrObjectConflict), must.Sprint(err))

		// a stale modify index
		_, _, err = kinds.Register(kind, &api.ObjectWriteOptions{CAS: api.CASIndex(created.ModifyIndex + 1)}, nil)
		must.Error(t, err)
		must.True(t, errors.Is(err, api.ErrObjectConflict), must.Sprint(err))

		// the current modify index
		kind.Columns = []*api.ObjectKindColumn{{Name: "Version", Path: "spec.version"}}
		_, _, err = kinds.Register(kind, &api.ObjectWriteOptions{CAS: api.CASIndex(created.ModifyIndex)}, nil)
		must.NoError(t, err)

		// a cas value that is not a number
		req, err := http.NewRequest(http.MethodPut, "/v1/object-kind/db.example.com/PostgresCluster?cas=x", encodeReq(kind))
		must.NoError(t, err)
		_, err = s.Server.ObjectKindSpecificRequest(httptest.NewRecorder(), req)
		must.ErrorContains(t, err, "cas")
	})
}

// A raw object write without ?namespace= goes to the namespace of the object
// in the body; with the parameter the two have to agree.
func TestHTTP_ObjectApply_BodyNamespace(t *testing.T) {
	ci.Parallel(t)
	httpTest(t, nil, func(s *TestAgent) {
		client := s.Client()
		_, err := client.Namespaces().Register(&api.Namespace{Name: "prod"}, nil)
		must.NoError(t, err)
		_, _, err = client.ObjectKinds().Register(&api.ObjectKind{
			Group:      "db.example.com",
			Kind:       "PostgresCluster",
			Namespaced: true,
			Schema:     testObjectSchema,
		}, nil, nil)
		must.NoError(t, err)

		body := func() *api.CustomObject {
			return &api.CustomObject{
				Group:     "db.example.com",
				Kind:      "PostgresCluster",
				Name:      "billing",
				Namespace: "prod",
				Spec:      map[string]any{"version": "16"},
			}
		}
		const path = "/v1/object/db.example.com/PostgresCluster/billing"

		req, err := http.NewRequest(http.MethodPut, path, encodeReq(body()))
		must.NoError(t, err)
		out, err := s.Server.ObjectSpecificRequest(httptest.NewRecorder(), req)
		must.NoError(t, err)
		must.Eq(t, "prod", out.(*structs.CustomObject).Namespace)

		req, err = http.NewRequest(http.MethodPut, path+"?namespace=default", encodeReq(body()))
		must.NoError(t, err)
		_, err = s.Server.ObjectSpecificRequest(httptest.NewRecorder(), req)
		must.ErrorContains(t, err, "does not match the request namespace")

		// no namespace anywhere: the default namespace
		obj := body()
		obj.Namespace = ""
		req, err = http.NewRequest(http.MethodPut, path, encodeReq(obj))
		must.NoError(t, err)
		out, err = s.Server.ObjectSpecificRequest(httptest.NewRecorder(), req)
		must.NoError(t, err)
		must.Eq(t, structs.DefaultNamespace, out.(*structs.CustomObject).Namespace)
	})
}

// The warnings of the servers come with the answer to the write of an object and to its
// deletion, also if nothing is written.
func TestHTTP_Object_Warnings(t *testing.T) {
	ci.Parallel(t)
	httpTest(t, nil, func(s *TestAgent) {
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			kind, err := s.Agent.Server().State().ObjectKindByName(nil, structs.VMGroup, structs.VMStoreKind)
			if err == nil && kind == nil {
				err = errors.New("the kind VMStore is not there yet")
			}
			return err
		}), wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond)))

		objects := s.Client().Objects()
		digest := "sha256:" + strings.Repeat("a", 64)
		store := &api.CustomObject{Group: structs.VMGroup, Kind: structs.VMStoreKind, Name: "company", Spec: map[string]any{
			"use": "images", "type": "https", "blocked": []any{digest},
			"image": map[string]any{"debian-13": map[string]any{"url": "https://example.com/x", "checksum": digest}},
		}}
		for _, dryRun := range []bool{true, false} {
			_, meta, err := objects.Apply(store, &api.ObjectWriteOptions{DryRun: dryRun}, nil)
			must.NoError(t, err)
			must.Len(t, 1, meta.Warnings)
			must.StrContains(t, meta.Warnings[0], "debian-13")
		}
		for _, dryRun := range []bool{true, false} {
			_, meta, err := objects.Delete(structs.VMGroup, structs.VMStoreKind, "company", &api.ObjectWriteOptions{DryRun: dryRun}, nil)
			must.NoError(t, err)
			must.Len(t, 1, meta.Warnings)
			must.StrContains(t, meta.Warnings[0], digest)
		}
	})
}
