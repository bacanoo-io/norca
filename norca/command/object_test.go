// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/command/agent"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

func TestObjectCommands_Implements(t *testing.T) {
	ci.Parallel(t)
	var _ cli.Command = &ObjectKindCommand{}
	var _ cli.Command = &ObjectKindApplyCommand{}
	var _ cli.Command = &ObjectKindListCommand{}
	var _ cli.Command = &ObjectKindInspectCommand{}
	var _ cli.Command = &ObjectKindDeleteCommand{}
	var _ cli.Command = &ObjectCommand{}
	var _ cli.Command = &ObjectApplyCommand{}
	var _ cli.Command = &ObjectListCommand{}
	var _ cli.Command = &ObjectGetCommand{}
	var _ cli.Command = &ObjectDeleteCommand{}
	var _ cli.Command = &ObjectEventsCommand{}
	var _ cli.Command = &ObjectScaleCommand{}
}

const testCLIObjectSchema = `{
  "type": "object",
  "properties": {
    "spec": {
      "type": "object",
      "required": ["version"],
      "properties": {
        "version":  {"type": "string"},
        "replicas": {"type": "integer", "default": 1},
        "storage":  {"type": "string", "default": "10GiB"}
      }
    }
  }
}`

const testCLIObjectKind = `
kind "PostgresCluster" {
  group  = "db.example.com"
  schema = file("pg.schema.json")

  rule {
    expression = "!has(oldSelf) || quantity(self.spec.storage) >= quantity(oldSelf.spec.storage)"
    message    = "Storage cannot be reduced."
  }

  columns {
    column "Version" { path = "spec.version" }
    column "Ready"   { path = "status.conditions[?type=='Ready'].status" }
  }

  scale {
    spec_path   = "spec.replicas"
    status_path = "status.replicas"
  }
}
`

func TestParseObjectKind(t *testing.T) {
	ci.Parallel(t)

	dir := t.TempDir()
	must.NoError(t, os.WriteFile(filepath.Join(dir, "pg.schema.json"), []byte(testCLIObjectSchema), 0o600))
	path := filepath.Join(dir, "pg.hcl")

	kind, err := parseObjectKind(path, []byte(testCLIObjectKind), false)
	must.NoError(t, err)
	must.Eq(t, "db.example.com/PostgresCluster", kind.KindRef())
	must.True(t, kind.Namespaced)
	must.Eq(t, testCLIObjectSchema, kind.Schema)
	must.Len(t, 1, kind.Rules)
	must.Eq(t, []*api.ObjectKindColumn{
		{Name: "Version", Path: "spec.version"},
		{Name: "Ready", Path: "status.conditions[?type=='Ready'].status"},
	}, kind.Columns)
	must.Eq(t, "spec.replicas", kind.Scale.SpecPath)

	_, err = parseObjectKind(path, []byte(`kind "X" { group = "g" schema = "{}" unknown = 1 }`), false)
	must.Error(t, err)

	kind, err = parseObjectKind("kind.json", []byte(`{"Group": "g.example.com", "Kind": "X", "Schema": "{}"}`), false)
	must.NoError(t, err)
	must.False(t, kind.Namespaced)
}

func TestParseCustomObject(t *testing.T) {
	ci.Parallel(t)

	spec := `
kind       = "db.example.com/PostgresCluster"
name       = "billing"
namespace  = "prod"
labels     = { team = "finance" }
managed_by = "gitops"

spec {
  version  = "16"
  replicas = 3
  tags     = ["a", "b"]
  backup { schedule = "0 2 * * *" }
  user "alice" { admin = true }
  user "bob"   { admin = false }
  volume { size = "10GiB" }
  volume { size = "20GiB" }
}
`
	obj, err := parseCustomObject("billing.hcl", []byte(spec), false)
	must.NoError(t, err)
	must.Eq(t, "db.example.com", obj.Group)
	must.Eq(t, "PostgresCluster", obj.Kind)
	must.Eq(t, "billing", obj.Name)
	must.Eq(t, "prod", obj.Namespace)
	must.Eq(t, "gitops", obj.ManagedBy)
	must.Eq(t, map[string]string{"team": "finance"}, obj.Labels)
	must.Eq(t, map[string]any{
		"version":  "16",
		"replicas": json.Number("3"),
		"tags":     []any{"a", "b"},
		"backup":   map[string]any{"schedule": "0 2 * * *"},
		"user": map[string]any{
			"alice": map[string]any{"admin": true},
			"bob":   map[string]any{"admin": false},
		},
		"volume": []any{map[string]any{"size": "10GiB"}, map[string]any{"size": "20GiB"}},
	}, obj.Spec)

	// The spec as an attribute.
	obj, err = parseCustomObject("x.hcl", []byte(`kind = "g.example.com/X"
name = "x"
spec = { a = { b = 1 } }`), false)
	must.NoError(t, err)
	must.Eq(t, map[string]any{"a": map[string]any{"b": json.Number("1")}}, obj.Spec)

	for _, bad := range []string{
		`name = "x"`,
		`kind = "nogroup"
name = "x"`,
		`kind = "g/X"
name = "x"
other = 1`,
		`kind = "g/X"
name = "x"
spec { a = 1 }
spec { b = 1 }`,
	} {
		_, err := parseCustomObject("bad.hcl", []byte(bad), false)
		must.Error(t, err, must.Sprint(bad))
	}

	// Finalizers and owners.
	obj, err = parseCustomObject("x.hcl", []byte(`kind = "g.example.com/X"
name       = "x"
finalizers = ["example.com/cleanup"]
owner {
  kind = "g.example.com/Parent"
  name = "p"
}
spec {}`), false)
	must.NoError(t, err)
	must.Eq(t, []string{"example.com/cleanup"}, obj.Finalizers)
	must.Eq(t, []*api.ObjectOwnerReference{{Kind: "g.example.com/Parent", Name: "p"}}, obj.Owners)

	obj, err = parseCustomObject("x.json", []byte(`{"Group": "g", "Kind": "X", "Name": "x", "Spec": {"a": 1}}`), false)
	must.NoError(t, err)
	must.Eq(t, map[string]any{"a": json.Number("1")}, obj.Spec)
}

func TestObjectCommands_Run(t *testing.T) {
	ci.Parallel(t)

	srv, _, url := testServer(t, false, nil)
	defer srv.Shutdown()

	dir := t.TempDir()
	must.NoError(t, os.WriteFile(filepath.Join(dir, "pg.schema.json"), []byte(testCLIObjectSchema), 0o600))
	kindPath := filepath.Join(dir, "pg.hcl")
	must.NoError(t, os.WriteFile(kindPath, []byte(testCLIObjectKind), 0o600))

	run := func(cmd cli.Command, ui *cli.MockUi, args ...string) int {
		return cmd.Run(append([]string{"-address", url}, args...))
	}

	// object-kind apply (dry run first)
	ui := cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectKindApplyCommand{Meta: Meta{Ui: ui}}, ui, "-dry-run", kindPath), must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), "dry run")
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectKindApplyCommand{Meta: Meta{Ui: ui}}, ui, kindPath), must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), `"db.example.com/PostgresCluster"`)

	// object-kind list / inspect
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectKindListCommand{Meta: Meta{Ui: ui}}, ui))
	must.StrContains(t, ui.OutputWriter.String(), "db.example.com/PostgresCluster")
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectKindInspectCommand{Meta: Meta{Ui: ui}}, ui, "db.example.com/PostgresCluster"))
	must.StrContains(t, ui.OutputWriter.String(), "Storage cannot be reduced.")
	must.StrContains(t, ui.OutputWriter.String(), `"required"`)

	// object apply
	objPath := filepath.Join(dir, "billing.hcl")
	must.NoError(t, os.WriteFile(objPath, []byte(`
kind   = "db.example.com/PostgresCluster"
name   = "billing"
labels = { team = "finance" }
spec {
  version = "16"
  storage = "100GiB"
}
`), 0o600))
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectApplyCommand{Meta: Meta{Ui: ui}}, ui, "-dry-run", objPath), must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), `"replicas": 1`)
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectApplyCommand{Meta: Meta{Ui: ui}}, ui, objPath), must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), "generation 1")

	// A stale -cas is a conflict.
	ui = cli.NewMockUi()
	must.Eq(t, 1, run(&ObjectApplyCommand{Meta: Meta{Ui: ui}}, ui, "-cas", "1", objPath))
	must.StrContains(t, ui.ErrorWriter.String(), "read it again and retry")

	// The oldSelf rule rejects reducing the storage.
	smaller := filepath.Join(dir, "smaller.hcl")
	must.NoError(t, os.WriteFile(smaller, []byte(`
kind = "db.example.com/PostgresCluster"
name = "billing"
spec {
  version = "16"
  storage = "50GiB"
}
`), 0o600))
	ui = cli.NewMockUi()
	must.Eq(t, 1, run(&ObjectApplyCommand{Meta: Meta{Ui: ui}}, ui, smaller))
	must.StrContains(t, ui.ErrorWriter.String(), "Storage cannot be reduced.")

	// A controller writes the status.
	client, err := api.NewClient(&api.Config{Address: url})
	must.NoError(t, err)
	_, _, err = client.Objects().UpdateStatus("db.example.com", "PostgresCluster", "billing", map[string]any{
		"observedGeneration": 1,
		"conditions":         []any{map[string]any{"type": "Ready", "status": "True", "reason": "Running"}},
	}, nil, nil)
	must.NoError(t, err)

	// object list shows the kind's columns.
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectListCommand{Meta: Meta{Ui: ui}}, ui, "-label", "team=finance", "db.example.com/PostgresCluster"), must.Sprint(ui.ErrorWriter.String()))
	out := ui.OutputWriter.String()
	must.StrContains(t, out, "Version")
	must.StrContains(t, out, "Ready")
	must.StrContains(t, out, "billing")
	must.StrContains(t, out, "True")
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectListCommand{Meta: Meta{Ui: ui}}, ui, "-label", "team=web", "db.example.com/PostgresCluster"))
	must.StrContains(t, ui.OutputWriter.String(), "No objects found")

	// object get
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectGetCommand{Meta: Meta{Ui: ui}}, ui, "db.example.com/PostgresCluster", "billing"), must.Sprint(ui.ErrorWriter.String()))
	out = ui.OutputWriter.String()
	must.StrContains(t, out, "team=finance")
	must.StrContains(t, out, "Running")
	must.StrContains(t, out, `"storage": "100GiB"`)
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectGetCommand{Meta: Meta{Ui: ui}}, ui, "-json", "db.example.com/PostgresCluster", "billing"))
	must.StrContains(t, ui.OutputWriter.String(), `"Generation": 1`)

	// object scale shows and sets the count; the change is in the events.
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectScaleCommand{Meta: Meta{Ui: ui}}, ui, "db.example.com/PostgresCluster/billing"), must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), "Replicas")
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectScaleCommand{Meta: Meta{Ui: ui}}, ui, "-message", "more load", "db.example.com/PostgresCluster", "billing", "3"), must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), "3")
	ui = cli.NewMockUi()
	must.Eq(t, 1, run(&ObjectScaleCommand{Meta: Meta{Ui: ui}}, ui, "db.example.com/PostgresCluster/billing", "-1"))
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectEventsCommand{Meta: Meta{Ui: ui}}, ui, "db.example.com/PostgresCluster", "billing"), must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), "Scaled")
	must.StrContains(t, ui.OutputWriter.String(), "more load")
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectGetCommand{Meta: Meta{Ui: ui}}, ui, "db.example.com/PostgresCluster", "billing"))
	must.StrContains(t, ui.OutputWriter.String(), "Recent Events")

	// The kind can't be deleted while it has objects.
	ui = cli.NewMockUi()
	must.Eq(t, 1, run(&ObjectKindDeleteCommand{Meta: Meta{Ui: ui}}, ui, "db.example.com/PostgresCluster"))

	// An object with a finalizer is only marked for deletion.
	_, _, err = client.Objects().Apply(&api.CustomObject{Group: "db.example.com", Kind: "PostgresCluster", Name: "fin",
		Spec: map[string]any{"version": "16"}, Finalizers: []string{"example.com/cleanup"}}, nil, nil)
	must.NoError(t, err)
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectDeleteCommand{Meta: Meta{Ui: ui}}, ui, "-propagation", "orphan", "db.example.com/PostgresCluster", "fin"), must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), "marked for deletion")
	must.StrContains(t, ui.OutputWriter.String(), "example.com/cleanup")
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectGetCommand{Meta: Meta{Ui: ui}}, ui, "db.example.com/PostgresCluster", "fin"))
	must.StrContains(t, ui.OutputWriter.String(), "Deleting")
	_, _, err = client.Objects().UpdateFinalizers("db.example.com", "PostgresCluster", "fin", nil, []string{"example.com/cleanup"}, nil, nil)
	must.NoError(t, err)

	// object delete
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectDeleteCommand{Meta: Meta{Ui: ui}}, ui, "-dry-run", "db.example.com/PostgresCluster", "billing"))
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectDeleteCommand{Meta: Meta{Ui: ui}}, ui, "db.example.com/PostgresCluster", "billing"), must.Sprint(ui.ErrorWriter.String()))
	ui = cli.NewMockUi()
	must.Eq(t, 1, run(&ObjectGetCommand{Meta: Meta{Ui: ui}}, ui, "db.example.com/PostgresCluster", "billing"))

	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectKindDeleteCommand{Meta: Meta{Ui: ui}}, ui, "db.example.com/PostgresCluster"), must.Sprint(ui.ErrorWriter.String()))
}

// An integer above 2^53 is the same all the way: from the file through the CLI,
// the agent and the state into the event, which a controller reads, from the
// status that it writes back, and in the object that is read again.
func TestObjectCommands_NumbersAllTheWay(t *testing.T) {
	ci.Parallel(t)

	srv, _, url := testServer(t, false, nil)
	defer srv.Shutdown()
	client, err := api.NewClient(&api.Config{Address: url})
	must.NoError(t, err)

	const group, kindName, id, large = "ids.example.com", "Id", "9007199254740993", "18446744073709551615"
	_, _, err = client.ObjectKinds().Register(&api.ObjectKind{
		Group: group, Kind: kindName, Namespaced: true,
		Schema: `{"properties": {"spec": {"properties": {"filled": {"type": "integer", "default": ` + id + `}, "size": {"type": "integer"}}}}}`,
		Rules:  []*api.ObjectKindRule{{Expression: "self.spec.id == " + id, Message: "another id"}},
		Scale:  &api.ObjectKindScale{SpecPath: "spec.size"},
	}, nil, nil)
	must.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, err := client.EventStream().Stream(ctx, map[api.Topic][]string{api.TopicCustomObject: {group + "/" + kindName}}, 0, nil)
	must.NoError(t, err)

	path := filepath.Join(t.TempDir(), "o.hcl")
	must.NoError(t, os.WriteFile(path, []byte("kind = \""+group+"/"+kindName+"\"\nname = \"o\"\nspec {\n  id = "+id+
		"\n  large = "+large+"\n  size = 2\n  half = 0.5\n}\n"), 0o600))
	ui := cli.NewMockUi()
	must.Eq(t, 0, (&ObjectApplyCommand{Meta: Meta{Ui: ui}}).Run([]string{"-address", url, path}), must.Sprint(ui.ErrorWriter.String()))

	expected := map[string]any{"id": json.Number(id), "large": json.Number(large), "size": json.Number("2"),
		"half": json.Number("0.5"), "filled": json.Number(id)}
	var read *api.CustomObject
	for read == nil {
		select {
		case evs := <-events:
			must.NoError(t, evs.Err)
			for _, ev := range evs.Events {
				if ev.Type == api.CustomObjectUpserted {
					read, err = ev.CustomObject()
					must.NoError(t, err)
				}
			}
		case <-time.After(30 * time.Second):
			t.Fatal("no event of the object")
		}
	}
	must.Eq(t, expected, read.Spec)

	status := map[string]any{"observedGeneration": 1, "seen": read.Spec["id"], "large": uint64(1<<64 - 1)}
	_, _, err = client.Objects().UpdateStatus(group, kindName, "o", status, nil, nil)
	must.NoError(t, err)

	got, _, err := client.Objects().Get(group, kindName, "o", nil)
	must.NoError(t, err)
	must.Eq(t, expected, got.Spec)
	must.Eq(t, map[string]any{"observedGeneration": json.Number("1"), "seen": json.Number(id), "large": json.Number(large)}, got.Status)

	// Written again as it was read, it is no change.
	again, _, err := client.Objects().Apply(got, nil, nil)
	must.NoError(t, err)
	must.Eq(t, got.ModifyIndex, again.ModifyIndex)

	scaled, _, err := client.Objects().SetScale(group, kindName, "o", 3, "", nil, nil)
	must.NoError(t, err)
	must.Eq(t, 3, scaled.Replicas)

	ui = cli.NewMockUi()
	must.Eq(t, 0, (&ObjectGetCommand{Meta: Meta{Ui: ui}}).Run([]string{"-address", url, "-json", group + "/" + kindName, "o"}))
	out := ui.OutputWriter.String()
	for _, text := range []string{`"id": ` + id, `"large": ` + large, `"size": 3`, `"seen": ` + id} {
		must.StrContains(t, out, text)
	}
	ui = cli.NewMockUi()
	must.Eq(t, 0, (&ObjectListCommand{Meta: Meta{Ui: ui}}).Run([]string{"-address", url,
		"-t", `{{range .}}{{.Spec.id}} {{if gt .Spec.size 2.0}}more{{end}}{{end}}`, group + "/" + kindName}), must.Sprint(ui.ErrorWriter.String()))
	must.Eq(t, id+" more\n", ui.OutputWriter.String())
}

// The view of a node group tells how many static nodes stand by for it, which its status
// does not have.
func TestObjectGetCommand_StaticStandbyNodes(t *testing.T) {
	ci.Parallel(t)

	srv, client, url := testServer(t, true, func(c *agent.Config) {
		c.Client.Meta = map[string]string{"norca.scale_standby": "edge.dc1, workers"}
	})
	defer srv.Shutdown()
	waitForNodes(t, client)

	get := func(name, pool string, extra map[string]any) string {
		spec := map[string]any{"pool": pool, "datacenter": "dc1", "max": 3, "provider": "fake"}
		maps.Copy(spec, extra)
		_, _, err := client.Objects().Apply(&api.CustomObject{Group: "norca.io", Kind: "NodeGroup", Name: name, Spec: spec}, nil, nil)
		must.NoError(t, err)
		ui := cli.NewMockUi()
		code := (&ObjectGetCommand{Meta: Meta{Ui: ui}}).Run([]string{"-address", url, "norca.io/NodeGroup", name})
		must.Zero(t, code, must.Sprint(ui.ErrorWriter.String()))
		for line := range strings.Lines(ui.OutputWriter.String()) {
			if name, count, ok := strings.Cut(line, "="); ok && strings.TrimSpace(name) == "Static Standby Nodes" {
				return strings.TrimSpace(count)
			}
		}
		return "none"
	}
	must.Eq(t, "1", get("workers", "default", nil))
	must.Eq(t, "1", get("edge.dc1", "default", nil))
	must.Eq(t, "0", get("edge-dc1", "default", nil), must.Sprint("a dot is no wildcard"))
	must.Eq(t, "0", get("work", "default", nil), must.Sprint("a part of a name is not the name"))
	must.Eq(t, "0", get("gpu", "gpu", nil))
}

// A repeated delete in the orphan mode of an object that waits for what it
// owns in a foreground deletion removes the object at once, and the command
// says so (review finding MUK-31). The reply was the object with the mark of
// the foreground deletion, and the command printed "is marked for deletion
// (foreground)" of an object that was gone.
func TestObjectDeleteCommand_OrphanRemovesAnObjectBeingDeleted(t *testing.T) {
	ci.Parallel(t)

	srv, client, url := testServer(t, false, nil)
	defer srv.Shutdown()

	dir := t.TempDir()
	must.NoError(t, os.WriteFile(filepath.Join(dir, "pg.schema.json"), []byte(testCLIObjectSchema), 0o600))
	kindPath := filepath.Join(dir, "pg.hcl")
	must.NoError(t, os.WriteFile(kindPath, []byte(testCLIObjectKind), 0o600))

	run := func(cmd cli.Command, args ...string) int {
		return cmd.Run(append([]string{"-address", url}, args...))
	}
	const kindRef = "db.example.com/PostgresCluster"

	ui := cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectKindApplyCommand{Meta: Meta{Ui: ui}}, kindPath), must.Sprint(ui.ErrorWriter.String()))

	// The owner has no finalizer; the object it owns has one that nobody
	// removes, so the foreground deletion of the owner waits.
	_, _, err := client.Objects().Apply(&api.CustomObject{Group: "db.example.com", Kind: "PostgresCluster", Name: "owner",
		Spec: map[string]any{"version": "16"}}, nil, nil)
	must.NoError(t, err)
	_, _, err = client.Objects().Apply(&api.CustomObject{Group: "db.example.com", Kind: "PostgresCluster", Name: "held",
		Spec: map[string]any{"version": "16"}, Finalizers: []string{"example.com/never-removed"},
		Owners: []*api.ObjectOwnerReference{{Kind: kindRef, Name: "owner"}}}, nil, nil)
	must.NoError(t, err)

	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectDeleteCommand{Meta: Meta{Ui: ui}}, "-propagation", "foreground", kindRef, "owner"), must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), "is marked for deletion (foreground)")

	// The dry run changes nothing.
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectDeleteCommand{Meta: Meta{Ui: ui}}, "-dry-run", "-propagation", "orphan", kindRef, "owner"), must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), "can be deleted")
	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectGetCommand{Meta: Meta{Ui: ui}}, kindRef, "owner"), must.Sprint(ui.ErrorWriter.String()))

	ui = cli.NewMockUi()
	must.Eq(t, 0, run(&ObjectDeleteCommand{Meta: Meta{Ui: ui}}, "-propagation", "orphan", kindRef, "owner"), must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), `Successfully deleted object "db.example.com/PostgresCluster/owner"!`)
	must.StrNotContains(t, ui.OutputWriter.String(), "marked for deletion")

	// The object is gone.
	ui = cli.NewMockUi()
	must.Eq(t, 1, run(&ObjectGetCommand{Meta: Meta{Ui: ui}}, kindRef, "owner"))
}

func TestParseObjectScaleArgs(t *testing.T) {
	ci.Parallel(t)

	g, k, n, count, err := parseObjectScaleArgs([]string{"db.example.com/PG/billing", "3"})
	must.NoError(t, err)
	must.Eq(t, []string{"db.example.com", "PG", "billing"}, []string{g, k, n})
	must.Eq(t, int64(3), *count)

	g, k, n, count, err = parseObjectScaleArgs([]string{"db.example.com/PG", "billing"})
	must.NoError(t, err)
	must.Eq(t, []string{"db.example.com", "PG", "billing"}, []string{g, k, n})
	must.Nil(t, count)

	for _, bad := range [][]string{{}, {"db.example.com/PG"}, {"db.example.com/PG/billing", "x"}, {"a/b/c", "1", "2"}} {
		_, _, _, _, err := parseObjectScaleArgs(bad)
		must.Error(t, err, must.Sprint(bad))
	}
}

// "object apply" and "object delete" show the warnings of the servers, also in a dry run,
// and end well.
func TestObjectCommands_Warnings(t *testing.T) {
	ci.Parallel(t)
	srv, client, url := testServer(t, false, nil)
	defer srv.Shutdown()
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		_, _, err := client.ObjectKinds().Info("vm.norca.io", "VMStore", nil)
		return err
	}), wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond)))

	digest := "sha256:" + strings.Repeat("a", 64)
	path := filepath.Join(t.TempDir(), "company.json")
	must.NoError(t, os.WriteFile(path, []byte(`{"Group": "vm.norca.io", "Kind": "VMStore", "Name": "company", "Spec": {
  "use": "images", "type": "https", "blocked": ["`+digest+`"],
  "image": {"debian-13": {"url": "https://example.com/x", "checksum": "`+digest+`"}}}}`), 0o600))
	for _, tc := range []struct {
		command func(Meta) cli.Command
		args    []string
		warning string
	}{
		{func(m Meta) cli.Command { return &ObjectApplyCommand{Meta: m} }, []string{"-json", "-dry-run", path}, "debian-13"},
		{func(m Meta) cli.Command { return &ObjectApplyCommand{Meta: m} }, []string{"-json", path}, "debian-13"},
		{func(m Meta) cli.Command { return &ObjectDeleteCommand{Meta: m} }, []string{"-dry-run", "vm.norca.io/VMStore", "company"}, digest},
		{func(m Meta) cli.Command { return &ObjectDeleteCommand{Meta: m} }, []string{"vm.norca.io/VMStore", "company"}, digest},
	} {
		ui := cli.NewMockUi()
		code := tc.command(Meta{Ui: ui}).Run(append([]string{"-address", url}, tc.args...))
		must.Eq(t, 0, code, must.Sprint(ui.ErrorWriter.String()))
		must.StrContains(t, ui.ErrorWriter.String(), "Object Warnings")
		must.StrContains(t, ui.ErrorWriter.String(), tc.warning)
	}
}
