// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"

	"github.com/shoenig/test/must"
)

func gateTestJob() *Job {
	job := testJob()
	job.Gate = &JobGate{Approval: true}
	for _, tg := range job.TaskGroups {
		tg.Update = DefaultUpdateStrategy.Copy()
	}
	return job
}

// The mark of a gated version is not part of the spec: a resubmission of
// the same spec is no change.
func TestJob_SpecChanged_IgnoresGated(t *testing.T) {
	job := gateTestJob()
	marked := job.Copy()
	marked.Gated = true
	must.False(t, job.SpecChanged(marked))
	must.False(t, marked.SpecChanged(job))

	off := job.Copy()
	off.Gate = nil
	must.True(t, job.SpecChanged(off), must.Sprint("the gate block is part of the spec"))
}

// The gate is refused on a job that creates no deployments.
func TestJob_Validate_Gate(t *testing.T) {
	job := gateTestJob()
	must.NoError(t, job.validateGate())

	batch := gateTestJob()
	batch.Type = JobTypeBatch
	must.ErrorContains(t, batch.validateGate(), "a batch job creates no deployments to hold")

	system := gateTestJob()
	system.Type = JobTypeSystem
	must.ErrorContains(t, system.validateGate(), "a system job creates no deployments to hold")

	noUpdate := gateTestJob()
	for _, tg := range noUpdate.TaskGroups {
		tg.Update = nil
	}
	must.ErrorContains(t, noUpdate.validateGate(), "has no update strategy")

	none := gateTestJob()
	none.Gate = nil
	none.Type = JobTypeBatch
	must.NoError(t, none.validateGate())
}

// Copies do not share the gates.
func TestGate_Copy(t *testing.T) {
	job := gateTestJob()
	c := job.Copy()
	c.Gate.Approval = false
	must.True(t, job.Gate.Approval)

	d := NewDeployment(job, 50)
	d.Gate = &DeploymentGate{WaitingSince: 1}
	dc := d.Copy()
	dc.Gate.Decision = DeploymentGateApproved
	must.Eq(t, "", d.Gate.Decision)
}

// The job diff shows the gate.
func TestJobDiff_Gate(t *testing.T) {
	old := gateTestJob()
	added := old.Copy()
	old.Gate = nil
	diff, err := old.Diff(added, false)
	must.NoError(t, err)
	must.Eq(t, DiffTypeEdited, diff.Type)
	var gate *ObjectDiff
	for _, o := range diff.Objects {
		if o.Name == "Gate" {
			gate = o
		}
	}
	must.NotNil(t, gate)
	must.Eq(t, DiffTypeAdded, gate.Type)
	must.Len(t, 1, gate.Fields)
	must.Eq(t, "Approval", gate.Fields[0].Name)
	must.Eq(t, "true", gate.Fields[0].New)

	// The mark alone is no difference.
	marked := added.Copy()
	marked.Gated = true
	diff, err = added.Diff(marked, false)
	must.NoError(t, err)
	must.Eq(t, DiffTypeNone, diff.Type)
}

// Review finding M10: a gate that asks for no approval is no gate, on any
// job.
func TestJob_Validate_GateWithoutApproval(t *testing.T) {
	for _, gate := range []*JobGate{{}, {Approval: false}} {
		batch := gateTestJob()
		batch.Type = JobTypeBatch
		batch.Gate = gate
		must.NoError(t, batch.validateGate())
	}

	// The gate needs an update strategy in every task group.
	two := gateTestJob()
	other := two.TaskGroups[0].Copy()
	other.Name = "other"
	other.Update = nil
	two.TaskGroups = append(two.TaskGroups, other)
	must.ErrorContains(t, two.validateGate(), "update strategy")
}
