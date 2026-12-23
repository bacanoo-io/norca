// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/shoenig/test/must"
)

// TestFleet_ChosenNode: the simulated operator follows the table that the tests of the
// operator follow too. A change of the table goes into both repositories.
func TestFleet_ChosenNode(t *testing.T) {
	raw, err := os.ReadFile("testdata/scale_down_choice.json")
	must.NoError(t, err)
	var cases []struct {
		Name  string
		Nodes []struct {
			Name                           string
			Allocs                         int
			Protected, Irreplaceable, Down bool
			Stuck                          bool // the servers find no other place for its work
		}
		List         []string
		Off, Minutes int
		Chosen       string
	}
	must.NoError(t, json.Unmarshal(raw, &cases))
	must.SliceNotEmpty(t, cases)
	now := time.Now()
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			var nodes []leavingNode
			for i, n := range tc.Nodes {
				nodes = append(nodes, leavingNode{id: n.Name, allocs: n.Allocs, created: uint64(i + 1),
					mayGo: !n.Protected && !n.Irreplaceable && !n.Down && !n.Stuck})
			}
			want, status := len(nodes)-1, map[string]any{}
			if tc.List != nil {
				list := []any{}
				for _, name := range tc.List {
					list = append(list, map[string]any{"id": name, "name": name})
				}
				status["scaleDownNodes"] = map[string]any{
					"replicas": float64(want + tc.Off), "nodes": list,
					"time": now.Add(-time.Duration(tc.Minutes) * time.Minute).UTC().Format(time.RFC3339),
				}
			}
			must.Eq(t, tc.Chosen, chosenNode(nodes, status, want, now))
		})
	}
}
