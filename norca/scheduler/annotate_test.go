// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"reflect"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestAnnotateTaskGroup_Updates(t *testing.T) {
	ci.Parallel(t)

	annotations := &structs.PlanAnnotations{
		DesiredTGUpdates: map[string]*structs.DesiredUpdates{
			"foo": {
				Ignore:            1,
				Place:             2,
				Migrate:           3,
				Stop:              4,
				InPlaceUpdate:     5,
				DestructiveUpdate: 6,
				Canary:            7,
				Interrupted:       8,
				Failed:            11,
				Done:              9,
				Rerun:             10,
			},
		},
	}

	tgDiff := &structs.TaskGroupDiff{
		Type: structs.DiffTypeEdited,
		Name: "foo",
	}
	expected := &structs.TaskGroupDiff{
		Type: structs.DiffTypeEdited,
		Name: "foo",
		Updates: map[string]uint64{
			UpdateTypeIgnore:            1,
			UpdateTypeCreate:            2,
			UpdateTypeMigrate:           3,
			UpdateTypeDestroy:           4,
			UpdateTypeInplaceUpdate:     5,
			UpdateTypeDestructiveUpdate: 6,
			UpdateTypeCanary:            7,
			UpdateTypeInterrupted:       8,
			UpdateTypeFailed:            11,
			UpdateTypeDone:              9,
			UpdateTypeRerun:             10,
		},
	}

	if err := annotateTaskGroup(tgDiff, annotations, false); err != nil {
		t.Fatalf("annotateTaskGroup(%#v, %#v) failed: %#v", tgDiff, annotations, err)
	}

	if !reflect.DeepEqual(tgDiff, expected) {
		t.Fatalf("got %#v, want %#v", tgDiff, expected)
	}
}

func TestAnnotateCountChange_NonEdited(t *testing.T) {
	ci.Parallel(t)

	tg := &structs.TaskGroupDiff{}
	tgOrig := &structs.TaskGroupDiff{}
	annotateCountChange(tg)
	if !reflect.DeepEqual(tgOrig, tg) {
		t.Fatalf("annotateCountChange(%#v) should not have caused any annotation: %#v", tgOrig, tg)
	}
}

func TestAnnotateCountChange(t *testing.T) {
	ci.Parallel(t)

	up := &structs.FieldDiff{
		Type: structs.DiffTypeEdited,
		Name: "Count",
		Old:  "1",
		New:  "3",
	}
	down := &structs.FieldDiff{
		Type: structs.DiffTypeEdited,
		Name: "Count",
		Old:  "3",
		New:  "1",
	}
	tgUp := &structs.TaskGroupDiff{
		Type:   structs.DiffTypeEdited,
		Fields: []*structs.FieldDiff{up},
	}
	tgDown := &structs.TaskGroupDiff{
		Type:   structs.DiffTypeEdited,
		Fields: []*structs.FieldDiff{down},
	}

	// Test the up case
	if err := annotateCountChange(tgUp); err != nil {
		t.Fatalf("annotateCountChange(%#v) failed: %v", tgUp, err)
	}
	countDiff := tgUp.Fields[0]
	if len(countDiff.Annotations) != 1 || countDiff.Annotations[0] != AnnotationForcesCreate {
		t.Fatalf("incorrect annotation: %#v", tgUp)
	}

	// Test the down case
	if err := annotateCountChange(tgDown); err != nil {
		t.Fatalf("annotateCountChange(%#v) failed: %v", tgDown, err)
	}
	countDiff = tgDown.Fields[0]
	if len(countDiff.Annotations) != 1 || countDiff.Annotations[0] != AnnotationForcesDestroy {
		t.Fatalf("incorrect annotation: %#v", tgDown)
	}
}

func TestAnnotateTask_NonEdited(t *testing.T) {
	ci.Parallel(t)

	tgd := &structs.TaskGroupDiff{Type: structs.DiffTypeNone}
	td := &structs.TaskDiff{Type: structs.DiffTypeNone}
	tdOrig := &structs.TaskDiff{Type: structs.DiffTypeNone}
	annotateTask(td, tgd, true)
	if !reflect.DeepEqual(tdOrig, td) {
		t.Fatalf("annotateTask(%#v) should not have caused any annotation: %#v", tdOrig, td)
	}
}

func TestAnnotateTask(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		group, task structs.DiffType
		restarts    bool
		want        string
	}{
		{structs.DiffTypeAdded, structs.DiffTypeAdded, false, AnnotationForcesCreate},
		{structs.DiffTypeDeleted, structs.DiffTypeDeleted, false, AnnotationForcesDestroy},
		{structs.DiffTypeEdited, structs.DiffTypeEdited, false, AnnotationForcesInplaceUpdate},
		{structs.DiffTypeEdited, structs.DiffTypeEdited, true, AnnotationForcesDestructiveUpdate},
		{structs.DiffTypeEdited, structs.DiffTypeAdded, true, AnnotationForcesDestructiveUpdate},
		{structs.DiffTypeEdited, structs.DiffTypeDeleted, true, AnnotationForcesDestructiveUpdate},
	} {
		diff := &structs.TaskDiff{Type: tc.task}
		annotateTask(diff, &structs.TaskGroupDiff{Type: tc.group}, tc.restarts)
		must.Eq(t, []string{tc.want}, diff.Annotations, must.Sprintf("%+v", tc))
	}
}

// The mark of a changed task says what happens to its allocation, whichever change does it.
func TestAnnotate_Group(t *testing.T) {
	ci.Parallel(t)
	before := mock.Job()
	tg := before.TaskGroups[0]
	second := tg.Tasks[0].Copy()
	second.Name = "second"
	tg.Tasks = append(tg.Tasks, second)
	constraint := func(tg *structs.TaskGroup) {
		tg.Tasks[1].Constraints = []*structs.Constraint{{LTarget: "${meta.a}", RTarget: "b", Operand: "="}}
	}
	inPlace, destroy := []string{AnnotationForcesInplaceUpdate}, []string{AnnotationForcesDestructiveUpdate}

	for name, tc := range map[string]struct {
		change  func(*structs.TaskGroup)
		updates structs.DesiredUpdates
		marks   [2][]string // of the first and the second task
	}{
		"in place":                              {constraint, structs.DesiredUpdates{InPlaceUpdate: 2}, [2][]string{nil, inPlace}},
		"the node does not fit":                 {constraint, structs.DesiredUpdates{InPlaceUpdate: 1, DestructiveUpdate: 1}, [2][]string{nil, destroy}},
		"canaries for a node that does not fit": {constraint, structs.DesiredUpdates{Canary: 1, Ignore: 2}, [2][]string{nil, destroy}},
		"another task restarts": {func(tg *structs.TaskGroup) {
			constraint(tg)
			tg.Tasks[0].User = "bob"
		}, structs.DesiredUpdates{}, [2][]string{destroy, destroy}},
		"the group restarts": {func(tg *structs.TaskGroup) {
			constraint(tg)
			tg.EphemeralDisk.SizeMB++
		}, structs.DesiredUpdates{}, [2][]string{nil, destroy}},
		"a task more": {func(tg *structs.TaskGroup) {
			constraint(tg)
			tg.Tasks[0].Name = "third"
		}, structs.DesiredUpdates{}, [2][]string{nil, destroy}},
	} {
		t.Run(name, func(t *testing.T) {
			after := before.Copy()
			tc.change(after.TaskGroups[0])
			diff, err := before.Diff(after, true)
			must.NoError(t, err)
			must.NoError(t, Annotate(diff, &structs.Plan{Annotations: &structs.PlanAnnotations{
				DesiredTGUpdates: map[string]*structs.DesiredUpdates{"web": &tc.updates},
			}}, before, after))
			for _, task := range diff.TaskGroups[0].Tasks {
				switch task.Name {
				case "web":
					if task.Type != structs.DiffTypeDeleted {
						must.Eq(t, tc.marks[0], task.Annotations)
					}
				case "second":
					must.Eq(t, tc.marks[1], task.Annotations)
				default:
					must.Eq(t, destroy, task.Annotations)
				}
			}
		})
	}
}

// A job plan of a new job, of a new group and of a removed one has no two versions to compare.
func TestAnnotate_NewAndRemoved(t *testing.T) {
	ci.Parallel(t)
	job, other := mock.Job(), mock.Job()
	other.ID, other.TaskGroups[0].Name = job.ID, "other"
	for name, tc := range map[string]struct {
		before, after *structs.Job
		want          map[string]string
	}{
		"new job":   {nil, job, map[string]string{"web": AnnotationForcesCreate}},
		"new group": {other, job, map[string]string{"web": AnnotationForcesCreate, "other": AnnotationForcesDestroy}},
	} {
		diff, err := tc.before.Diff(tc.after, true)
		must.NoError(t, err)
		must.NoError(t, Annotate(diff, nil, tc.before, tc.after))
		must.Len(t, len(tc.want), diff.TaskGroups)
		for _, tg := range diff.TaskGroups {
			must.Eq(t, []string{tc.want[tg.Name]}, tg.Tasks[0].Annotations, must.Sprint(name))
		}
	}
}
