// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/command/agent"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/mitchellh/cli"
	"github.com/posener/complete"
	"github.com/shoenig/test/must"
)

var (
	_ cli.Command             = (*AllocMoveCommand)(nil)
	_ cli.CommandAutocomplete = (*AllocMoveCommand)(nil)
)

// The IDs of the stub server.
const (
	moveAllocID       = "a1a1a1a1-0000-0000-0000-000000000001"
	moveReplacementID = "b2b2b2b2-0000-0000-0000-000000000002"
	moveLaterID       = "c3c3c3c3-0000-0000-0000-000000000003"
	moveEvalID        = "e1e1e1e1-0000-0000-0000-000000000001"
	moveNextEvalID    = "e3e3e3e3-0000-0000-0000-000000000003"
	moveBlockedID     = "e2e2e2e2-0000-0000-0000-000000000002"
	moveOldNodeID     = "11111111-0000-0000-0000-000000000001"
	moveTargetNodeID  = "22222222-0000-0000-0000-000000000002"
	moveOtherNodeID   = "33333333-0000-0000-0000-000000000003"

	// moveIndex is the index of the write of the move.
	moveIndex = 100
)

// allocMoveStub is an HTTP server with the answers a test agent with few nodes
// cannot give. By default the allocation moves from n-1 to n-2 of dc1.
type allocMoveStub struct {
	*httptest.Server

	// move answers the request of the move, nil for a 200 with result.
	move   http.HandlerFunc
	result *api.AllocMoveResult

	// allocs are the allocations by ID; the ones of the job are jobAllocs.
	// stale is the answer to the first read of the moved one, nil for none.
	allocs    map[string]*api.Allocation
	stale     *api.Allocation
	jobAllocs []*api.AllocationListStub

	// failReads is how many reads of single allocations fail.
	failReads int

	// eval is the evaluation of the move, nextEval the one after it.
	eval, nextEval *api.Evaluation
	deployment     *api.Deployment
	jobEvals       []*api.Evaluation

	// nodes are the datacenters of the nodes that the token may read.
	nodes map[string]string

	mu sync.Mutex
	// moves are the bodies of the requests of a move, and paths the paths of
	// all requests.
	moves []api.AllocMoveOptions
	paths []string
}

func newAllocMoveStub(t *testing.T, mut ...func(*allocMoveStub)) *allocMoveStub {
	t.Helper()
	s := &allocMoveStub{
		result: &api.AllocMoveResult{
			AllocID: moveAllocID, Namespace: "team", JobID: "web", Group: "g",
			NodeID: moveOldNodeID, NodeName: "n-1", Datacenter: "dc1",
			TargetNodeID: moveTargetNodeID, TargetNodeName: "n-2", TargetDatacenter: "dc1",
			HintNodeID: moveTargetNodeID,
			Scored:     true, ScoreBefore: 0.5, ScoreAfter: 0.25,
			Moved: true, RequestedBy: "anonymous", EvalID: moveEvalID,
		},
		allocs: map[string]*api.Allocation{
			moveAllocID: {
				ID: moveAllocID, Namespace: "team", JobID: "web", TaskGroup: "g", Name: "web.g[0]",
				NodeID: moveOldNodeID, NodeName: "n-1",
				DesiredStatus: api.AllocDesiredStatusStop, ClientStatus: api.AllocClientStatusComplete,
				DesiredTransition: api.DesiredTransition{Migrate: pointer.Of(true)},
				NextAllocation:    moveReplacementID,
				CreateIndex:       10, ModifyIndex: moveIndex + 1,
			},
			moveReplacementID: {
				ID: moveReplacementID, Namespace: "team", JobID: "web", TaskGroup: "g", Name: "web.g[0]",
				NodeID: moveTargetNodeID, NodeName: "n-2", PreviousAllocation: moveAllocID,
				DesiredStatus: api.AllocDesiredStatusRun, ClientStatus: api.AllocClientStatusPending,
				CreateIndex: moveIndex + 1, ModifyIndex: moveIndex + 1,
			},
		},
		eval:  &api.Evaluation{ID: moveEvalID, Namespace: "team", JobID: "web", Status: api.EvalStatusComplete},
		nodes: map[string]string{moveOldNodeID: "dc1", moveTargetNodeID: "dc1", moveOtherNodeID: "dc1"},
	}
	for _, m := range mut {
		m(s)
	}
	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)
	return s
}

func (s *allocMoveStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paths = append(s.paths, r.URL.Path)

	reply := func(v any) {
		w.Header().Set("X-Nomad-Index", fmt.Sprint(moveIndex))
		_ = json.NewEncoder(w).Encode(v)
	}
	prefix := r.URL.Query().Get("prefix")
	path := strings.TrimPrefix(r.URL.Path, "/v1/")
	id := path[strings.LastIndex(path, "/")+1:]
	switch {
	case path == "allocations":
		out := []*api.AllocationListStub{}
		for _, a := range s.allocs {
			if strings.HasPrefix(a.ID, prefix) {
				out = append(out, a.Stub())
			}
		}
		reply(out)
	case path == "nodes":
		if s.nodes == nil {
			http.Error(w, "Permission denied", http.StatusForbidden)
			return
		}
		out := []*api.NodeListStub{}
		for id := range s.nodes {
			if strings.HasPrefix(id, prefix) {
				out = append(out, &api.NodeListStub{ID: id})
			}
		}
		reply(out)
	case path == "allocation/"+moveAllocID+"/move" && r.Method == http.MethodPut:
		var body api.AllocMoveOptions
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.moves = append(s.moves, body)
		if r.URL.Query().Get("namespace") != "team" {
			http.Error(w, "not the namespace of the allocation", http.StatusBadRequest)
			return
		}
		if s.move != nil {
			s.move(w, r)
			return
		}
		reply(s.result)
	case strings.HasPrefix(path, "allocation/") && s.failReads > 0:
		s.failReads--
		http.Error(w, "No cluster leader", http.StatusInternalServerError)
	case path == "allocation/"+moveAllocID && s.stale != nil:
		reply(s.stale)
		s.stale = nil
	case strings.HasPrefix(path, "allocation/") && s.allocs[id] != nil:
		reply(s.allocs[id])
	case path == "evaluation/"+moveEvalID && s.eval != nil:
		reply(s.eval)
	case path == "evaluation/"+moveNextEvalID && s.nextEval != nil:
		reply(s.nextEval)
	case path == "evaluation/"+moveEvalID+"/allocations":
		reply([]*api.AllocationListStub{})
	case strings.HasPrefix(path, "deployment/") && s.deployment != nil:
		reply(s.deployment)
	case path == "job/web/allocations":
		reply(s.jobAllocs)
	case path == "job/web/evaluations":
		reply(s.jobEvals)
	case strings.HasPrefix(path, "node/"):
		if s.nodes[id] == "" {
			http.Error(w, "Permission denied", http.StatusForbidden)
			return
		}
		reply(&api.Node{ID: id, Datacenter: s.nodes[id]})
	default:
		http.NotFound(w, r)
	}
}

func (s *allocMoveStub) seenMoves() []api.AllocMoveOptions {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.moves)
}

func (s *allocMoveStub) seenPaths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.paths)
}

// notLinked drops the link between the allocation and its replacement, as when
// the target was taken while the scheduler placed it.
func notLinked(s *allocMoveStub) {
	s.allocs[moveAllocID].NextAllocation = ""
	s.allocs[moveReplacementID].PreviousAllocation = ""
	s.jobAllocs = []*api.AllocationListStub{s.allocs[moveReplacementID].Stub(), s.allocs[moveAllocID].Stub()}
}

// notPlaced leaves the allocation without a replacement.
func notPlaced(s *allocMoveStub) {
	s.allocs[moveAllocID].NextAllocation = ""
	delete(s.allocs, moveReplacementID)
	s.jobAllocs = []*api.AllocationListStub{s.allocs[moveAllocID].Stub()}
}

// oldLink gives the allocation the link to a replacement from before the move,
// which was placed on the target while the client was disconnected and stopped once
// it was back.
func oldLink(s *allocMoveStub) {
	s.allocs[moveAllocID].NextAllocation = moveLaterID
	s.allocs[moveLaterID] = &api.Allocation{
		ID: moveLaterID, Namespace: "team", JobID: "web", TaskGroup: "g", Name: "web.g[0]",
		NodeID: moveTargetNodeID, NodeName: "n-2", PreviousAllocation: moveAllocID,
		DesiredStatus: api.AllocDesiredStatusStop, ClientStatus: api.AllocClientStatusComplete,
		CreateIndex: moveIndex - 50, ModifyIndex: moveIndex - 40,
	}
	s.jobAllocs = append(s.jobAllocs, s.allocs[moveLaterID].Stub())
}

// stillRuns leaves the allocation running, marked or not.
func stillRuns(marked bool) func(*allocMoveStub) {
	return func(s *allocMoveStub) {
		notPlaced(s)
		a := s.allocs[moveAllocID]
		a.DesiredStatus, a.ClientStatus = api.AllocDesiredStatusRun, api.AllocClientStatusRunning
		a.DesiredTransition.Migrate = pointer.Of(marked)
	}
}

// blockedEval adds a blocked evaluation of the job that could not place the
// groups.
func blockedEval(groups ...string) func(*allocMoveStub) {
	return func(s *allocMoveStub) {
		e := &api.Evaluation{ID: moveBlockedID, JobID: "web", Status: api.EvalStatusBlocked}
		for _, g := range groups {
			if e.FailedTGAllocs == nil {
				e.FailedTGAllocs = map[string]*api.AllocationMetric{}
			}
			e.FailedTGAllocs[g] = &api.AllocationMetric{}
		}
		s.jobEvals = []*api.Evaluation{s.eval, e}
	}
}

// replacementOn puts the replacement on a node.
func replacementOn(id, name string) func(*allocMoveStub) {
	return func(s *allocMoveStub) {
		s.allocs[moveReplacementID].NodeID, s.allocs[moveReplacementID].NodeName = id, name
	}
}

// toDC2 is a move to the datacenter dc2.
func toDC2(s *allocMoveStub) {
	s.result.TargetDatacenter = "dc2"
	s.result.HintNodeID, s.result.HintDatacenter = "", "dc2"
	s.nodes[moveTargetNodeID] = "dc2"
}

// refused is a refusal of the move with the warnings.
func refused(kind, reason string, warnings ...string) func(*allocMoveStub) {
	return func(s *allocMoveStub) {
		s.result.Moved, s.result.EvalID = false, ""
		s.result.RefusalKind, s.result.Refusal, s.result.Warnings = kind, reason, warnings
	}
}

// runAllocMove runs the command against the server and returns its exit code,
// its standard output and its standard error.
func runAllocMove(addr string, args ...string) (int, string, string) {
	ui := cli.NewMockUi()
	cmd := &AllocMoveCommand{Meta: Meta{Ui: ui}, settleWait: 50 * time.Millisecond, pollInterval: 5 * time.Millisecond}
	code := cmd.Run(append([]string{"-address=" + addr}, args...))
	return code, ui.OutputWriter.String(), ui.ErrorWriter.String()
}

// TestAllocMoveCommand_Run moves allocations between the nodes of real agents.
func TestAllocMoveCommand_Run(t *testing.T) {
	ci.Parallel(t)

	srv, client, addr := testServer(t, true, nil)
	waitForNodes(t, client)

	// A service and a batch job, both on the only node.
	place := func(id string, mut func(*api.Job)) *api.Allocation {
		t.Helper()
		job := testJob(id)
		job.Datacenters = []string{"dc1", "dc2"}
		job.TaskGroups[0].Tasks[0].SetConfig("run_for", "10m").SetConfig("kill_after", "10ms")
		mut(job)
		resp, _, err := client.Jobs().Register(job, nil)
		must.NoError(t, err)
		must.Zero(t, waitForSuccess(cli.NewMockUi(), client, fullId, t, resp.EvalID))
		allocID := getAllocFromJob(t, client, id)
		waitForAllocRunning(t, client, allocID)
		alloc, _, err := client.Allocations().Info(allocID, nil)
		must.NoError(t, err)
		return alloc
	}
	service := place("web", func(j *api.Job) {
		j.Type = pointer.Of("service")
		j.TaskGroups[0].Update = &api.UpdateStrategy{MaxParallel: pointer.Of(0)}
	})
	batch := place("report", func(j *api.Job) {})

	node := func(name, dc string) string {
		a, _, _ := testClient(t, name, func(c *agent.Config) {
			newClientAgentConfigFunc("", "", srv.GetConfig().AdvertiseAddrs.RPC)(c)
			c.Datacenter = dc
		})
		return a.Agent.Client().NodeID()
	}
	second, remote := node("second", "dc1"), node("remote", "dc2")

	run := func(want int, args ...string) (string, string) {
		t.Helper()
		ui := cli.NewMockUi()
		cmd := &AllocMoveCommand{Meta: Meta{Ui: ui}}
		code := cmd.Run(append([]string{"-address=" + addr}, args...))
		out, errOut := ui.OutputWriter.String(), ui.ErrorWriter.String()
		t.Logf("$ norca alloc move %s\n%s%s(exit code %d)", strings.Join(args, " "), out, errOut, code)
		must.Eq(t, want, code)
		return out, errOut
	}
	info := func(id string) *api.Allocation {
		t.Helper()
		a, _, err := client.Allocations().Info(id, nil)
		must.NoError(t, err)
		return a
	}

	// A dry run and a refusal change nothing.
	out, _ := run(0, "-dry-run", "-node", second, service.ID)
	must.StrContains(t, out, "nothing was changed")
	out, _ = run(2, "-node", service.NodeID[:8], service.ID[:8])
	must.StrContains(t, out, "same_node")
	must.StrNotContains(t, out, "-force")
	out, _ = run(2, "-node", second, batch.ID)
	must.StrContains(t, out, "-force")
	must.StrContains(t, out, "the replacement starts over")
	for _, a := range []*api.Allocation{service, batch} {
		now := info(a.ID)
		must.Eq(t, api.AllocDesiredStatusRun, now.DesiredStatus)
		must.False(t, now.DesiredTransition.ShouldMigrate())
	}

	// To a node, by a prefix.
	out, errOut := run(0, "-node", second[:12], service.ID)
	must.Eq(t, "", errOut)
	moved := info(info(service.ID).NextAllocation)
	must.Eq(t, second, moved.NodeID)
	must.StrContains(t, out, "Monitoring evaluation")
	must.StrContains(t, out, fmt.Sprintf("replacement %s is placed on", moved.ID[:8]))
	waitForAllocRunning(t, client, moved.ID)

	// To a datacenter, as JSON.
	out, errOut = run(0, "-json", "-datacenter", "dc2", moved.ID)
	must.Eq(t, "", errOut)
	var doc struct {
		Result      *api.AllocMoveResult
		Replacement *struct{ AllocID, NodeID, NodeName string }
	}
	must.NoError(t, json.Unmarshal([]byte(out), &doc))
	must.True(t, doc.Result.Moved)
	must.Eq(t, "dc2", doc.Result.HintDatacenter)
	must.NotNil(t, doc.Replacement)
	must.Eq(t, remote, doc.Replacement.NodeID)
	must.Eq(t, info(moved.ID).NextAllocation, doc.Replacement.AllocID)

	// A batch job, detached, to the best other node of its datacenter.
	out, _ = run(0, "-force", "-detach", batch.ID)
	must.StrContains(t, out, "Accepted with -force")
	must.StrNotContains(t, out, "Monitoring evaluation")
	waitForAllocStatus(t, client, batch.ID, api.AllocClientStatusComplete)
	must.Eq(t, second, info(info(batch.ID).NextAllocation).NodeID)
}

// TestAllocMoveCommand_ACL moves an allocation with the rights the help names, on
// servers with nodes that only the state knows. The group has a CSI volume with
// requested topologies only, which the servers cannot check.
func TestAllocMoveCommand_ACL(t *testing.T) {
	ci.Parallel(t)

	srv, _, addr := testServer(t, false, func(c *agent.Config) { c.ACL.Enabled = true })
	state := srv.Agent.Server().State()
	nodes := []*structs.Node{mock.Node(), mock.Node()}
	for i, n := range nodes {
		n.Name = fmt.Sprintf("n-%d", i+1)
		topology := &structs.CSITopology{Segments: map[string]string{"node": n.Name}}
		n.CSINodePlugins = map[string]*structs.CSIInfo{"foo": {
			PluginID: "foo", Healthy: true,
			NodeInfo: &structs.CSINodeInfo{ID: n.ID, MaxVolumes: 10, AccessibleTopology: topology},
		}}
		must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, uint64(1000+i), n))
	}
	const access, attachment = structs.CSIVolumeAccessModeMultiNodeMultiWriter, structs.CSIVolumeAttachmentModeFilesystem
	vol := structs.NewCSIVolume("vol", 1002)
	vol.PluginID, vol.Namespace = "foo", structs.DefaultNamespace
	vol.RequestedCapabilities = []*structs.CSIVolumeCapability{{AccessMode: access, AttachmentMode: attachment}}
	vol.RequestedTopologies = &structs.CSITopologyRequest{
		Required: []*structs.CSITopology{{Segments: map[string]string{"node": "n-1"}}},
	}
	must.NoError(t, state.UpsertCSIVolume(1002, []*structs.CSIVolume{vol}))

	job := mock.BatchJob()
	job.TaskGroups[0].Count = 1
	job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"data": {
		Name: "data", Type: structs.VolumeTypeCSI, Source: "vol", AccessMode: access, AttachmentMode: attachment,
	}}
	must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 1003, nil, job))
	alloc := mock.BatchAlloc()
	alloc.Job, alloc.JobID, alloc.NodeID, alloc.NodeName = job, job.ID, nodes[0].ID, nodes[0].Name
	alloc.TaskGroup = job.TaskGroups[0].Name
	alloc.Name = structs.AllocName(job.ID, alloc.TaskGroup, 0)
	alloc.ClientStatus = structs.AllocClientStatusRunning
	must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 1004, []*structs.Allocation{alloc}))

	token := func(index uint64, name string, capabilities ...string) string {
		return "-token=" + mock.CreatePolicyAndToken(t, state, index, name,
			mock.NamespacePolicy(structs.DefaultNamespace, "", capabilities)).SecretID
	}
	reader, mover := token(1005, "reader", "read-job"), token(1007, "mover", "read-job", "alloc-lifecycle")

	code, _, errOut := runAllocMove(addr, reader, alloc.ID)
	must.Eq(t, 1, code)
	must.StrContains(t, errOut, "Permission denied")
	must.StrNotContains(t, errOut, "may have been written")

	code, _, errOut = runAllocMove(addr, mover, "-node", nodes[1].ID[:8], alloc.ID)
	must.Eq(t, 1, code)
	must.StrContains(t, errOut, "needs the 'node:read' capability")

	code, out, _ := runAllocMove(addr, mover, "-node", nodes[1].ID, alloc.ID)
	must.Eq(t, 2, code)
	must.RegexMatch(t, regexp.MustCompile(
		`(?m)^-force would accept:\n  \* job .* starts over\nNot checked:\n  \* CSI volume vol has requested .*$`), out)

	code, out, errOut = runAllocMove(addr, mover, "-force", "-node", nodes[1].ID, alloc.ID)
	t.Log(out, errOut)
	must.Eq(t, 0, code)
	must.StrContains(t, out, "is placed on n-2")
}

// TestAllocMoveCommand_Moved checks what the command prints and requests for a
// move whose replacement is where it was asked for.
func TestAllocMoveCommand_Moved(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name  string
		setup func(*allocMoveStub)
		args  []string
		body  api.AllocMoveOptions
		out   []string
		not   string
	}{
		{
			name: "node, a full ID needs no node:read",
			setup: func(s *allocMoveStub) {
				s.nodes = nil
			},
			args: []string{"-node", moveTargetNodeID},
			body: api.AllocMoveOptions{NodeID: moveTargetNodeID},
			out: []string{
				"n-1 (11111111), datacenter dc1", "n-2 (22222222), datacenter dc1", "0.50 -> 0.25",
				"Allocation a1a1a1a1 moved: its replacement b2b2b2b2 is placed on n-2 (22222222)",
			},
		},
		{
			name: "node, a prefix",
			args: []string{"-node", "2222"},
			body: api.AllocMoveOptions{NodeID: moveTargetNodeID},
		},
		{
			name: "no target",
			body: api.AllocMoveOptions{},
		},
		{
			name:  "no target, another node of the datacenter than expected",
			setup: replacementOn(moveOtherNodeID, "n-3"),
			out:   []string{"is placed on n-3 (33333333)"},
		},
		{
			name: "datacenter, the expected node needs no node:read",
			setup: func(s *allocMoveStub) {
				toDC2(s)
				s.nodes = nil
			},
			args: []string{"-datacenter", "dc2"},
			body: api.AllocMoveOptions{Datacenter: "dc2"},
			out:  []string{"datacenter dc2, on a node the scheduler chooses (the best one now is n-2 (22222222))"},
		},
		{
			name: "datacenter, another node",
			setup: func(s *allocMoveStub) {
				toDC2(s)
				replacementOn(moveOtherNodeID, "n-3")(s)
				s.nodes[moveOtherNodeID] = "dc2"
			},
			args: []string{"-datacenter", "dc2"},
			body: api.AllocMoveOptions{Datacenter: "dc2"},
			out:  []string{"is placed on n-3 (33333333)"},
		},
		{
			name: "forced, with a warning of another kind",
			setup: func(s *allocMoveStub) {
				s.result.Forced = true
				s.result.Warnings, s.result.Unchecked = []string{"starts over"}, []string{"the volume"}
			},
			args: []string{"-force"},
			body: api.AllocMoveOptions{Force: true},
			out: []string{
				"Accepted with -force:\n  * starts over\n",
				"Not checked:\n  * the volume",
			},
		},
		{
			name:  "without the link",
			setup: notLinked,
			out:   []string{"replacement b2b2b2b2 is placed on n-2", "the data of its ephemeral disk did not move with it"},
		},
		{
			// The replacement failed at once and was rescheduled.
			name: "the replacement was replaced",
			setup: func(s *allocMoveStub) {
				replacementOn(moveOldNodeID, "n-1")(s)
				s.allocs[moveReplacementID].NextAllocation = moveLaterID
				s.allocs[moveLaterID] = &api.Allocation{
					ID: moveLaterID, NodeID: moveTargetNodeID, NodeName: "n-2", CreateIndex: moveIndex + 5,
				}
			},
			out: []string{"replacement c3c3c3c3 is placed on n-2"},
		},
		{
			// The first read of the allocation was older than its link.
			name: "the link is only in the replacement",
			setup: func(s *allocMoveStub) {
				notLinked(s)
				s.allocs[moveReplacementID].PreviousAllocation = moveAllocID
			},
			out: []string{"replacement b2b2b2b2 is placed on n-2"},
			not: "did not move with it",
		},
		{
			name: "a link from before the move, and a replacement without a link",
			setup: func(s *allocMoveStub) {
				notLinked(s)
				oldLink(s)
			},
			out: []string{"replacement b2b2b2b2 is placed on n-2", "the data of its ephemeral disk did not move with it"},
		},
		{
			name: "links in a circle",
			setup: func(s *allocMoveStub) {
				s.allocs[moveReplacementID].NextAllocation = moveReplacementID
			},
			out: []string{"replacement b2b2b2b2 is placed on n-2"},
		},
		{
			name: "without the link, and replaced since",
			setup: func(s *allocMoveStub) {
				replacementOn(moveOldNodeID, "n-1")(s)
				notLinked(s)
				later := *s.allocs[moveReplacementID]
				later.ID, later.NodeID, later.NodeName, later.CreateIndex = moveLaterID, moveTargetNodeID, "n-2", moveIndex+5
				s.allocs[moveLaterID] = &later
				s.jobAllocs = append([]*api.AllocationListStub{later.Stub()}, s.jobAllocs...)
			},
			out: []string{"replacement c3c3c3c3 is placed on n-2"},
		},
		{
			// A server that has not applied the move yet answers first: the
			// allocation is not marked, but its mark was not lost.
			name: "a read from before the move",
			setup: func(s *allocMoveStub) {
				stale := *s.allocs[moveAllocID]
				stale.DesiredStatus, stale.ClientStatus = api.AllocDesiredStatusRun, api.AllocClientStatusRunning
				stale.DesiredTransition, stale.NextAllocation, stale.ModifyIndex = api.DesiredTransition{}, "", moveIndex-1
				s.stale = &stale
			},
			out: []string{"replacement b2b2b2b2 is placed on n-2"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mut []func(*allocMoveStub)
			if tc.setup != nil {
				mut = append(mut, tc.setup)
			}
			s := newAllocMoveStub(t, mut...)
			code, out, errOut := runAllocMove(s.URL, append(tc.args, moveAllocID)...)
			must.Eq(t, 0, code, must.Sprint(out, errOut))
			must.Eq(t, "", errOut)
			must.Eq(t, []api.AllocMoveOptions{tc.body}, s.seenMoves())
			must.StrContains(t, out, "Monitoring evaluation \"e1e1e1e1\"")
			for _, want := range tc.out {
				must.StrContains(t, out, want)
			}
			if tc.not != "" {
				must.StrNotContains(t, out, tc.not)
			}
		})
	}
}

// TestAllocMoveCommand_NotOnTarget checks the exit code and the text for every
// move that was written and did not end where it was asked for.
func TestAllocMoveCommand_NotOnTarget(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name  string
		setup func(*allocMoveStub)
		args  []string
		want  []string
		// placed is whether the JSON document has a replacement.
		placed bool
	}{
		{
			name:   "another node",
			setup:  replacementOn(moveOtherNodeID, "n-3"),
			args:   []string{"-node", moveTargetNodeID},
			want:   []string{"moved, but not to the target: placed on n-3 (33333333)", "b2b2b2b2"},
			placed: true,
		},
		{
			name: "another node, without the link",
			setup: func(s *allocMoveStub) {
				replacementOn(moveOtherNodeID, "n-3")(s)
				notLinked(s)
			},
			args: []string{"-node", moveTargetNodeID},
			want: []string{
				"moved, but not to the target: placed on n-3 (33333333)",
				"the data of its ephemeral disk did not move with it",
			},
			placed: true,
		},
		{
			name:   "back on its node",
			setup:  replacementOn(moveOldNodeID, "n-1"),
			args:   []string{"-node", moveTargetNodeID},
			want:   []string{"moved, but not to the target: placed on n-1 (11111111)", "the node it came from", "could not take it any more"},
			placed: true,
		},
		{
			// It is in the datacenter that was asked for, but nothing moved.
			name:   "back on its node, its own datacenter",
			setup:  replacementOn(moveOldNodeID, "n-1"),
			args:   []string{"-datacenter", "dc1"},
			want:   []string{"moved, but not to the target: placed on n-1 (11111111)", "the node it came from"},
			placed: true,
		},
		{
			name: "another datacenter",
			setup: func(s *allocMoveStub) {
				toDC2(s)
				replacementOn(moveOtherNodeID, "n-3")(s)
			},
			args:   []string{"-datacenter", "dc2"},
			want:   []string{"moved, but not to the target: placed on n-3 (33333333)"},
			placed: true,
		},
		{
			name: "a datacenter the token cannot read",
			setup: func(s *allocMoveStub) {
				toDC2(s)
				replacementOn(moveOtherNodeID, "n-3")(s)
				delete(s.nodes, moveOtherNodeID)
			},
			args:   []string{"-datacenter", "dc2"},
			want:   []string{"placed on n-3 (33333333)", "datacenter dc2", "'node:read'"},
			placed: true,
		},
		{
			name: "blocked",
			setup: func(s *allocMoveStub) {
				notPlaced(s)
				blockedEval("other", "g")(s)
			},
			want: []string{"stopped, but not placed: evaluation e2e2e2e2 is blocked"},
		},
		{
			name: "blocked after too many plans",
			setup: func(s *allocMoveStub) {
				notPlaced(s)
				blockedEval()(s)
			},
			want: []string{"stopped, but not placed: evaluation e2e2e2e2 is blocked"},
		},
		{
			// It ended by itself before the scheduler stopped it.
			name: "blocked, and the allocation failed",
			setup: func(s *allocMoveStub) {
				stillRuns(true)(s)
				s.allocs[moveAllocID].ClientStatus = api.AllocClientStatusFailed
				blockedEval("g")(s)
			},
			want: []string{"stopped, but not placed: evaluation e2e2e2e2 is blocked"},
		},
		{
			name: "only another group is blocked",
			setup: func(s *allocMoveStub) {
				notPlaced(s)
				blockedEval("other")(s)
			},
			want: []string{"stopped, but no replacement was found", "norca job status"},
		},
		{
			// Nothing but a new allocation of the same group and name is its
			// replacement.
			name: "other allocations of the job",
			setup: func(s *allocMoveStub) {
				notPlaced(s)
				stub := func(mut func(*api.AllocationListStub)) {
					a := &api.AllocationListStub{
						ID: moveLaterID, TaskGroup: "g", Name: "web.g[0]", NodeID: moveTargetNodeID, CreateIndex: moveIndex + 1,
					}
					mut(a)
					s.jobAllocs = append(s.jobAllocs, a)
				}
				stub(func(a *api.AllocationListStub) { a.CreateIndex = moveIndex - 1 })
				stub(func(a *api.AllocationListStub) { a.Name = "web.g[1]" })
				stub(func(a *api.AllocationListStub) { a.TaskGroup = "other" })
				stub(func(a *api.AllocationListStub) { a.DeploymentStatus = &api.AllocDeploymentStatus{Canary: true} })
			},
			want: []string{"stopped, but no replacement was found"},
		},
		{
			// The candidate replaces another allocation, which is older than the
			// move, or gone.
			name: "replacements of other allocations",
			setup: func(s *allocMoveStub) {
				notPlaced(s)
				add := func(id, previous string, index uint64) {
					s.allocs[id] = &api.Allocation{
						ID: id, TaskGroup: "g", Name: "web.g[0]", NodeID: moveTargetNodeID, PreviousAllocation: previous, CreateIndex: index,
					}
					s.jobAllocs = append(s.jobAllocs, s.allocs[id].Stub())
				}
				const older, first, second, orphan = "d1d1d1d1", "d2d2d2d2", "d3d3d3d3", "d4d4d4d4"
				add(older, "", moveIndex-5)
				add(first, older, moveIndex+1)
				add(second, first, moveIndex+2)
				add(orphan, "d5d5d5d5", moveIndex+3)
			},
			want: []string{"stopped, but no replacement was found"},
		},
		{
			name: "a link from before the move, and blocked",
			setup: func(s *allocMoveStub) {
				notPlaced(s)
				oldLink(s)
				blockedEval("g")(s)
			},
			args: []string{"-node", moveTargetNodeID},
			want: []string{"stopped, but not placed: evaluation e2e2e2e2 is blocked"},
		},
		{
			name: "a link from before the move, and the mark was lost",
			setup: func(s *allocMoveStub) {
				stillRuns(false)(s)
				oldLink(s)
			},
			args: []string{"-node", moveTargetNodeID},
			want: []string{"still runs on n-1 (11111111) and is not marked any more"},
		},
		{
			name:  "the mark was lost",
			setup: stillRuns(false),
			want:  []string{"still runs on n-1 (11111111) and is not marked any more"},
		},
		{
			// No read is newer than the move, so nothing is known about the mark.
			name: "the servers are behind",
			setup: func(s *allocMoveStub) {
				stillRuns(false)(s)
				s.allocs[moveAllocID].ModifyIndex = moveIndex - 1
			},
			want: []string{"the server that answers is behind the move", "norca alloc status a1a1a1a1"},
		},
		{
			name:  "not stopped yet",
			setup: stillRuns(true),
			want:  []string{"still runs on n-1 (11111111)", "did not stop within", "norca eval status e1e1e1e1"},
		},
		{
			name:  "following fails",
			setup: func(s *allocMoveStub) { delete(s.allocs, moveReplacementID) },
			want:  []string{"The move was written", "404", "norca alloc status a1a1a1a1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newAllocMoveStub(t, tc.setup)
			args := append(tc.args, moveAllocID)

			code, out, errOut := runAllocMove(s.URL, args...)
			must.Eq(t, 1, code, must.Sprint(out, errOut))
			for _, want := range tc.want {
				must.StrContains(t, errOut, want)
			}

			// The same as JSON: the text is on standard error.
			code, out, errOut = runAllocMove(s.URL, append([]string{"-json"}, args...)...)
			must.Eq(t, 1, code)
			for _, want := range tc.want {
				must.StrContains(t, errOut, want)
			}
			var doc allocMoveOutput
			must.NoError(t, json.Unmarshal([]byte(out), &doc))
			must.True(t, doc.Result.Moved)
			must.Eq(t, tc.placed, doc.Replacement != nil)
			must.Len(t, 2, s.seenMoves())
		})
	}
}

// TestAllocMoveCommand_NoDeployment checks that the command does not follow the
// deployment that the evaluation of the move names. It is the one of the last
// update of the job, and tells nothing about the move.
func TestAllocMoveCommand_NoDeployment(t *testing.T) {
	ci.Parallel(t)

	s := newAllocMoveStub(t, notPlaced, blockedEval("g"), func(s *allocMoveStub) {
		s.deployment = &api.Deployment{ID: "d1d1d1d1-0000-0000-0000-000000000000", JobID: "web", Status: api.DeploymentStatusSuccessful,
			StatusDescription: "Deployment completed successfully"}
		s.eval.DeploymentID = s.deployment.ID
	})
	code, out, errOut := runAllocMove(s.URL, moveAllocID)
	must.Eq(t, 1, code)
	must.StrContains(t, out, "Monitoring evaluation")
	must.StrContains(t, errOut, "stopped, but not placed")
	must.StrNotContains(t, out, "Monitoring deployment")
	must.StrNotContains(t, out, "completed successfully")
	for _, path := range s.seenPaths() {
		must.StrNotContains(t, path, "/deployment/")
	}
}

// TestAllocMoveCommand_ReadFails checks that a read that fails after the move, as
// while the leader changes, does not hide where the replacement is.
func TestAllocMoveCommand_ReadFails(t *testing.T) {
	ci.Parallel(t)

	for name, setup := range map[string]func(*allocMoveStub){
		"the evaluation": func(s *allocMoveStub) { s.eval = nil },
		"the first reads of the allocations": func(s *allocMoveStub) {
			s.failReads = 3
		},
	} {
		t.Run(name, func(t *testing.T) {
			code, out, _ := runAllocMove(newAllocMoveStub(t, setup).URL, moveAllocID)
			must.Eq(t, 0, code)
			must.StrContains(t, out, "is placed on n-2")

			code, out, _ = runAllocMove(newAllocMoveStub(t, setup).URL, "-json", moveAllocID)
			must.Eq(t, 0, code)
			var doc allocMoveOutput
			must.NoError(t, json.Unmarshal([]byte(out), &doc))
			must.Eq(t, &allocMoveReplacement{moveReplacementID, moveTargetNodeID, "n-2"}, doc.Replacement)
		})
	}
}

// TestAllocMoveCommand_StrangeAnswer checks that an answer that is no refusal is
// taken as a move or a dry run only when it says so.
func TestAllocMoveCommand_StrangeAnswer(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name string
		args []string
		res  api.AllocMoveResult
		want string
	}{
		{"move", nil, api.AllocMoveResult{AllocID: moveAllocID}, "neither that the move was written"},
		{"detach", []string{"-detach"}, api.AllocMoveResult{AllocID: moveAllocID}, "neither that the move was written"},
		{"dry run", []string{"-dry-run"}, api.AllocMoveResult{AllocID: moveAllocID, Moved: true}, "not as to a dry run"},
	} {
		for _, format := range [][]string{nil, {"-json"}} {
			s := newAllocMoveStub(t, func(s *allocMoveStub) { s.result = &tc.res })
			code, _, errOut := runAllocMove(s.URL, append(append(format, tc.args...), moveAllocID)...)
			must.Eq(t, 1, code, must.Sprint(tc.name))
			must.StrContains(t, errOut, tc.want)
			must.StrContains(t, errOut, "norca alloc status a1a1a1a1")
		}
	}
}

// TestAllocMoveCommand_OldServers checks the error of a leader that does not know
// the call: nothing was written.
func TestAllocMoveCommand_OldServers(t *testing.T) {
	ci.Parallel(t)

	s := newAllocMoveStub(t, func(s *allocMoveStub) {
		s.move = func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "rpc error: rpc: can't find method Alloc.Move", http.StatusInternalServerError)
		}
	})
	code, _, errOut := runAllocMove(s.URL, moveAllocID)
	must.Eq(t, 1, code)
	must.StrContains(t, errOut, "can't find method Alloc.Move")
	must.StrContains(t, errOut, "Nothing was written: the servers are too old")
	must.StrNotContains(t, errOut, "may have been written")
}

func TestAllocMoveCommand_Refused(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name  string
		setup func(*allocMoveStub)
		args  []string
		want  []string
		not   []string
	}{
		{
			name:  "force does not help",
			setup: refused("no_fit", "the allocation does not fit node n-2: memory"),
			want:  []string{"Refused to move allocation a1a1a1a1: the allocation does not fit node n-2: memory (no_fit)", "Nothing was changed"},
			not:   []string{"-force", "Not checked"},
		},
		{
			name:  "force helps",
			setup: refused("version_change", "another version", "another version", "starts over"),
			want:  []string{"another version (version_change)", "-force would accept:\n  * another version\n  * starts over\n"},
			not:   []string{"Not checked"},
		},
		{
			// The note about the volume is nothing that force accepts.
			name: "force helps, and a volume is not checked",
			setup: func(s *allocMoveStub) {
				refused("batch_restart", "starts over", "starts over")(s)
				s.result.Unchecked = []string{"the volume"}
			},
			want: []string{"-force would accept:\n  * starts over\nNot checked:\n  * the volume"},
		},
		{
			name:  "dry run",
			setup: refused("no_fit", "no room"),
			args:  []string{"-dry-run"},
			want:  []string{"no room (no_fit)", "Nothing was changed"},
		},
		{
			name:  "detach",
			setup: refused("no_fit", "no room"),
			args:  []string{"-detach"},
			want:  []string{"no room (no_fit)"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newAllocMoveStub(t, tc.setup)
			args := append(tc.args, moveAllocID)
			code, out, errOut := runAllocMove(s.URL, args...)
			must.Eq(t, 2, code)
			must.Eq(t, "", errOut)
			for _, want := range tc.want {
				must.StrContains(t, out, want)
			}
			for _, not := range tc.not {
				must.StrNotContains(t, out, not)
			}

			code, out, errOut = runAllocMove(s.URL, append([]string{"-json"}, args...)...)
			must.Eq(t, 2, code)
			must.Eq(t, "", errOut)
			var doc allocMoveOutput
			must.NoError(t, json.Unmarshal([]byte(out), &doc))
			must.Eq(t, s.result, doc.Result)
			must.Nil(t, doc.Replacement)
		})
	}
}

func TestAllocMoveCommand_Fails(t *testing.T) {
	ci.Parallel(t)

	another := func(s *allocMoveStub) {
		id := "a1a1b2b2" + moveAllocID[8:]
		s.allocs[id] = &api.Allocation{ID: id, Namespace: "team"}
	}
	for _, tc := range []struct {
		name  string
		setup func(*allocMoveStub)
		args  []string
		want  string
	}{
		{name: "no argument", want: "This command takes one argument: <allocation>"},
		{name: "two arguments", args: []string{moveAllocID, moveAllocID}, want: "This command takes one argument: <allocation>"},
		{name: "unknown flag", args: []string{"-bad", moveAllocID}, want: "flag provided but not defined"},
		{name: "both targets", args: []string{"-node", moveTargetNodeID, "-datacenter", "dc2", moveAllocID}, want: "-node and -datacenter cannot be used together"},
		{name: "empty node", args: []string{"-node", "", moveAllocID}, want: "The -node flag has no value"},
		{name: "empty datacenter", args: []string{"-datacenter=", moveAllocID}, want: "The -datacenter flag has no value"},
		{name: "one character", args: []string{"a"}, want: "at least two characters"},
		{name: "unknown allocation", args: []string{"ffff"}, want: "No allocation(s) with prefix or id \"ffff\" found"},
		{name: "a prefix of an odd length", args: []string{"a1a"}, want: ""},
		{name: "another prefix of an odd length", args: []string{"a1b"}, want: "No allocation(s) with prefix or id \"a1b\" found"},
		{name: "two allocations", setup: another, args: []string{"a1a1"}, want: "Prefix matched multiple allocations"},
		{name: "unknown node", args: []string{"-node", "ffff", moveAllocID}, want: "No node(s) with prefix or id \"ffff\" found"},
		{name: "another prefix of an odd length for the node", args: []string{"-node", "223", moveAllocID}, want: "No node(s) with prefix or id \"223\" found"},
		{
			name:  "a prefix of a node without node:read",
			setup: func(s *allocMoveStub) { s.nodes = nil },
			args:  []string{"-node", "2222", moveAllocID},
			want:  "needs the 'node:read' capability",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mut []func(*allocMoveStub)
			if tc.setup != nil {
				mut = append(mut, tc.setup)
			}
			s := newAllocMoveStub(t, mut...)
			code, _, errOut := runAllocMove(s.URL, tc.args...)
			if tc.want == "" {
				must.Eq(t, 0, code)
				return
			}
			must.Eq(t, 1, code)
			must.StrContains(t, errOut, tc.want)
			must.SliceEmpty(t, s.seenMoves())
		})
	}

	code, _, errOut := runAllocMove("nope", "foobar")
	must.Eq(t, 1, code)
	must.StrContains(t, errOut, "Error querying allocation")
}

// TestAllocMoveCommand_OutcomeUnknown checks that every error of the move but a
// 4xx answer tells to check the allocation, and that the request is not
// repeated.
func TestAllocMoveCommand_OutcomeUnknown(t *testing.T) {
	ci.Parallel(t)

	status := func(code int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, body, code) }
	}
	const check = `norca alloc status a1a1a1a1`
	for _, tc := range []struct {
		name    string
		move    http.HandlerFunc
		want    string
		unknown bool
	}{
		{
			name:    "the servers do not know",
			move:    status(500, "rpc error: the outcome of the move is unknown, check the allocation: leadership lost while committing log"),
			want:    "rpc error: the outcome of the move is unknown, check the allocation: leadership lost while committing log",
			unknown: true,
		},
		{name: "the leader died", move: status(500, "rpc error: EOF"), want: "rpc error: EOF", unknown: true},
		{
			name: "the connection was closed",
			move: func(w http.ResponseWriter, _ *http.Request) {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = conn.Close()
				}
			},
			want:    "EOF",
			unknown: true,
		},
		{
			name:    "a broken answer",
			move:    func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"AllocID": `)) },
			want:    "Error moving allocation",
			unknown: true,
		},
		{name: "denied", move: status(403, "Permission denied"), want: "Permission denied"},
		{name: "bad request", move: status(400, "requires all servers to run"), want: "requires all servers to run"},
		{name: "rate limited", move: status(429, "too many requests"), want: "too many requests"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, flags := range [][]string{nil, {"-json"}, {"-detach"}, {"-dry-run"}} {
				s := newAllocMoveStub(t, func(s *allocMoveStub) { s.move = tc.move })
				code, out, errOut := runAllocMove(s.URL, append(flags, moveAllocID)...)
				must.Eq(t, 1, code)
				must.Eq(t, "", out)
				must.StrContains(t, errOut, tc.want)
				must.Len(t, 1, s.seenMoves())
				// A dry run writes nothing.
				if tc.unknown && !s.seenMoves()[0].DryRun {
					must.StrContains(t, errOut, check)
				} else {
					must.StrNotContains(t, errOut, check)
				}
			}
		})
	}
}

func TestAllocMoveCommand_DryRun(t *testing.T) {
	ci.Parallel(t)

	s := newAllocMoveStub(t, toDC2, func(s *allocMoveStub) {
		s.result.DryRun, s.result.Moved, s.result.EvalID = true, false, ""
	})
	code, out, errOut := runAllocMove(s.URL, "-dry-run", "-datacenter", "dc2", moveAllocID)
	must.Eq(t, 0, code)
	must.Eq(t, "", errOut)
	must.Eq(t, []api.AllocMoveOptions{{Datacenter: "dc2", DryRun: true}}, s.seenMoves())
	must.StrContains(t, out, "Dry run, nothing was changed")
	must.StrContains(t, out, "on a node the scheduler chooses")
	must.StrNotContains(t, out, "Evaluation")
	must.SliceNotContains(t, s.seenPaths(), "/v1/evaluation/"+moveEvalID)
}

func TestAllocMoveCommand_Detach(t *testing.T) {
	ci.Parallel(t)

	s := newAllocMoveStub(t)
	code, out, errOut := runAllocMove(s.URL, "-detach", moveAllocID)
	must.Eq(t, 0, code)
	must.Eq(t, "", errOut)
	must.StrContains(t, out, moveEvalID)
	must.SliceNotContains(t, s.seenPaths(), "/v1/evaluation/"+moveEvalID)
}

// TestAllocMoveCommand_JSON checks that standard output has only the document.
func TestAllocMoveCommand_JSON(t *testing.T) {
	ci.Parallel(t)

	parse := func(out string) map[string]any {
		t.Helper()
		var doc map[string]any
		must.NoError(t, json.Unmarshal([]byte(out), &doc))
		must.MapLen(t, 2, doc)
		must.MapContainsKeys(t, doc, []string{"Result", "Replacement"})
		return doc
	}

	// The document waits for the evaluation, and for the one after it.
	s := newAllocMoveStub(t, func(s *allocMoveStub) {
		s.eval.Status, s.eval.NextEval = api.EvalStatusFailed, moveNextEvalID
		s.nextEval = &api.Evaluation{ID: moveNextEvalID, Status: api.EvalStatusPending}
	})
	time.AfterFunc(100*time.Millisecond, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.nextEval.Status = api.EvalStatusComplete
	})
	start := time.Now()
	code, out, errOut := runAllocMove(s.URL, "-json", moveAllocID)
	must.Eq(t, 0, code)
	must.Eq(t, "", errOut)
	must.GreaterEq(t, 100*time.Millisecond, time.Since(start))
	doc := parse(out)
	must.Eq(t, map[string]any{
		"AllocID": moveReplacementID, "NodeID": moveTargetNodeID, "NodeName": "n-2",
	}, doc["Replacement"].(map[string]any))
	must.Eq(t, moveEvalID, doc["Result"].(map[string]any)["EvalID"].(string))

	for _, flag := range []string{"-detach", "-dry-run"} {
		s := newAllocMoveStub(t, func(s *allocMoveStub) { s.result.DryRun = flag == "-dry-run" })
		code, out, errOut := runAllocMove(s.URL, "-json", flag, moveAllocID)
		must.Eq(t, 0, code)
		must.Eq(t, "", errOut)
		must.Nil(t, parse(out)["Replacement"])
	}
}

func TestAllocMoveCommand_AutocompleteArgs(t *testing.T) {
	ci.Parallel(t)

	srv, _, addr := testServer(t, false, nil)
	state := srv.Agent.Server().State()
	alloc, node := mock.Alloc(), mock.Node()
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
	must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 1001, []*structs.Allocation{alloc}))

	cmd := &AllocMoveCommand{Meta: Meta{Ui: cli.NewMockUi(), flagAddress: addr}}
	must.Eq(t, []string{alloc.ID}, cmd.AutocompleteArgs().Predict(complete.Args{Last: alloc.ID[:5]}))
	flags := cmd.AutocompleteFlags()
	must.Eq(t, []string{node.ID}, flags["-node"].Predict(complete.Args{Last: node.ID[:5]}))
	for _, name := range []string{"-datacenter", "-dry-run", "-force", "-detach", "-json", "-address"} {
		must.MapContainsKey(t, flags, name)
	}
}

// TestAllocMoveCommand_JSON_NotLinked checks that the lost data is told also for
// a move that ended on its target.
func TestAllocMoveCommand_JSON_NotLinked(t *testing.T) {
	ci.Parallel(t)

	s := newAllocMoveStub(t, notLinked)
	code, out, errOut := runAllocMove(s.URL, "-json", moveAllocID)
	must.Eq(t, 0, code)
	must.StrContains(t, errOut, "the data of its ephemeral disk did not move with it")
	var doc allocMoveOutput
	must.NoError(t, json.Unmarshal([]byte(out), &doc))
	must.NotNil(t, doc.Replacement)
}

// TestAllocMoveCommand_Registered checks that the program has the command and
// that its help names every flag.
func TestAllocMoveCommand_Registered(t *testing.T) {
	ci.Parallel(t)

	factory, ok := Commands(nil, nil)["alloc move"]
	must.True(t, ok)
	cmd, err := factory()
	must.NoError(t, err)
	for _, flag := range []string{"-node=", "-datacenter=", "-dry-run", "-force", "-detach", "-json"} {
		must.StrContains(t, cmd.Help(), "\n  "+flag)
	}
}
