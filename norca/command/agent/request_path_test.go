// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"strconv"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestPathParts(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		url, prefix string
		parts       []string
	}{
		{"/v1/release/web/rollback", "/v1/release/", []string{"web", "rollback"}},
		{"/v1/release/web%2Frollback", "/v1/release/", []string{"web/rollback"}},
		{"/v1/release/web%2frollback/plan?x=/a", "/v1/release/", []string{"web/rollback", "plan"}},
		{"/v1/release/100%25%2F%23", "/v1/release/", []string{"100%/#"}},
		{"/v1/release/a%252Fb", "/v1/release/", []string{"a%2Fb"}},
		{"/v1/release/", "/v1/release/", []string{""}},
		{"/v1/rele%61se/web", "/v1/release/", []string{"web"}},
		// The routes match the unescaped path, so this comes to the handler
		// of the node pools, and it names no node pool.
		{"/v1/node/pool%2Fx", "/v1/node/pool/", []string{""}},
		{"/v1/node%2Fpool/x", "/v1/node/pool/", []string{""}},
	} {
		req, err := http.NewRequest(http.MethodGet, tc.url, nil)
		must.NoError(t, err)
		must.Eq(t, tc.parts, pathParts(req, tc.prefix), must.Sprint(tc.url))
	}
}

func TestSplitJobPath(t *testing.T) {
	ci.Parallel(t)

	for path, want := range map[string][2]string{
		"web":                      {"web", ""},
		"a/b":                      {"a/b", ""},
		"a%2Fb":                    {"a/b", ""},
		"a/b/scale":                {"a/b", "scale"}, // a client that does not escape
		"db%2Fservices":            {"db/services", ""},
		"db%2Fservices/services":   {"db/services", "services"},
		"cron/periodic/force":      {"cron", "periodic/force"},
		"cron%2Fperiodic/force":    {"cron/periodic/force", ""},
		"cron/periodic-1700000000": {"cron/periodic-1700000000", ""},
	} {
		id, action := splitJobPath(path)
		must.Eq(t, want, [2]string{id, action}, must.Sprint(path))
	}
}

// Every action that is cut off the path of a job has a handler: without one the
// request would be taken for one on the job itself.
func TestJobSpecificRequest_Actions(t *testing.T) {
	ci.Parallel(t)

	file, err := parser.ParseFile(token.NewFileSet(), "job_endpoint.go", nil, 0)
	must.NoError(t, err)

	var handled []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "JobSpecificRequest" {
			continue
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			if clause, ok := n.(*ast.CaseClause); ok {
				for _, expr := range clause.List {
					action, err := strconv.Unquote(expr.(*ast.BasicLit).Value)
					must.NoError(t, err)
					handled = append(handled, action)
				}
			}
			return true
		})
	}
	must.SliceContainsAll(t, structs.JobPathActions, handled)
}

// A "/" in an identifier stays a part of it: the request does not reach another
// object, nor an action of one.
func TestHTTP_SlashInIdentifier(t *testing.T) {
	ci.Parallel(t)

	httpTest(t, nil, func(s *TestAgent) {
		c := s.Client()

		t.Run("object", func(t *testing.T) {
			_, _, err := c.ObjectKinds().Register(&api.ObjectKind{Group: "test.io", Kind: "Db", Namespaced: true,
				Schema: `{"type":"object","properties":{"spec":{"type":"object"},"status":{"type":"object","additionalProperties":true}}}`}, nil, nil)
			must.NoError(t, err)
			_, _, err = c.Objects().Apply(&api.CustomObject{Group: "test.io", Kind: "Db", Name: "web", Spec: map[string]any{}}, nil, nil)
			must.NoError(t, err)
			_, _, err = c.Objects().UpdateStatus("test.io", "Db", "web", map[string]any{"ready": true}, nil, nil)
			must.NoError(t, err)

			_, _, err = c.Objects().Apply(&api.CustomObject{Group: "test.io", Kind: "Db", Name: "web/status", Spec: map[string]any{}}, nil, nil)
			must.ErrorContains(t, err, "400")
			got, _, err := c.Objects().Get("test.io", "Db", "web", nil)
			must.NoError(t, err)
			must.Eq(t, map[string]any{"ready": true}, got.Status)
		})

		t.Run("release", func(t *testing.T) {
			release := func(description string) *api.ReleaseApplyRequest {
				return &api.ReleaseApplyRequest{Pack: &api.ReleasePack{Name: "p", Version: "1"}, Resources: []*api.ReleaseResource{{
					Type: api.ReleaseResourceNodePool, NodePool: &api.NodePool{Name: "slash", Description: description}}}}
			}
			for _, d := range []string{"one", "two"} {
				_, _, err := c.Releases().Apply("web", release(d), nil)
				must.NoError(t, err)
			}
			_, _, err := c.Releases().Apply("web/rollback", release("three"), nil)
			must.Error(t, err)
			pool, _, err := c.NodePools().Info("slash", nil)
			must.NoError(t, err)
			must.Eq(t, "two", pool.Description)
		})

		t.Run("volume", func(t *testing.T) {
			store := s.server.State()
			t.Cleanup(state.CreateTestCSIPlugin(store, "slash"))
			must.NoError(t, store.UpsertCSIVolume(900000, []*structs.CSIVolume{{ID: "real", Namespace: "default", PluginID: "slash",
				AccessMode: structs.CSIVolumeAccessModeMultiNodeSingleWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}))
			err := c.CSIVolumes().Deregister("real/delete", false, nil)
			must.ErrorContains(t, err, "real/delete")
			_, _, err = c.CSIVolumes().Info("real", nil)
			must.NoError(t, err)
		})

		t.Run("job", func(t *testing.T) {
			job := func(id string) *api.Job {
				return &api.Job{ID: pointer.Of(id), Name: pointer.Of(id), Type: pointer.Of("service"), Datacenters: []string{"dc1"},
					TaskGroups: []*api.TaskGroup{{Name: pointer.Of("g"), Tasks: []*api.Task{{Name: "t", Driver: "mock_driver",
						Config: map[string]any{"run_for": "10s"}}}}}}
			}
			_, _, err := c.Jobs().Register(job("team/db"), nil)
			must.NoError(t, err)
			_, _, err = c.Jobs().Info("team/db", nil)
			must.NoError(t, err)
			for _, path := range []string{"/v1/job/team/db/summary", "/v1/job/team%2Fdb/summary"} {
				var summary api.JobSummary
				_, err = c.Raw().Query(path, &summary, nil)
				must.NoError(t, err)
				must.Eq(t, "team/db", summary.JobID)
			}

			// A client that does not escape could not name this one.
			_, _, err = c.Jobs().Register(job("db/services"), nil)
			must.ErrorContains(t, err, `Job ID ends in "/services"`)

			// One that is there already can be read and stopped.
			old := mock.Job()
			old.ID = "db/services"
			must.NoError(t, s.server.State().UpsertJob(structs.MsgTypeTestSetup, 900001, nil, old))
			got, _, err := c.Jobs().Info("db/services", nil)
			must.NoError(t, err)
			must.Eq(t, "db/services", *got.ID)
			_, _, err = c.Jobs().Deregister("db/services", true, nil)
			must.NoError(t, err)
		})

		t.Run("route", func(t *testing.T) {
			// The routes match the unescaped path.
			_, _, err := c.Nodes().Info("pool/default", nil)
			must.ErrorContains(t, err, "404")
		})
	})
}
