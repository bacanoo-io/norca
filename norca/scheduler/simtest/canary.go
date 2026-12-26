// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// DeployPromote promotes the canaries of the job Name when they are healthy, as an
	// operator does.
	DeployPromote Kind = "deploy-promote"
	// DeployFail fails the deployment of the job Name.
	DeployFail Kind = "deploy-fail"
	// DeployPause pauses the deployment of the job Name, or resumes it when it is paused.
	DeployPause Kind = "deploy-pause"
	// DeployCollect deletes the deployments of the job Name that ended, as the garbage
	// collection does.
	DeployCollect Kind = "deploy-collect"
)

// CanaryConfig makes the runs of InterruptConfig with service jobs, most of whose versions
// have canaries. Their deployments are promoted, fail, or are paused. Other versions have no
// canary, or no update block. In the end each job gets a version without canaries: a group
// whose canaries wait does not come to its count.
func CanaryConfig() Config {
	cfg := InterruptConfig()
	cfg.Shape = func(g *Gen, j *JobSpec) {
		j.Type = "service"
		Interrupted(g, j)
		for i := range j.Groups {
			tg := &j.Groups[i]
			switch {
			case g.Chance(60):
				tg.Update = &UpdateSpec{MaxParallel: g.Between(1, 3), Canary: g.Between(1, 2)}
			case g.Chance(50):
				tg.Update = &UpdateSpec{MaxParallel: g.Between(1, 3)}
			default:
				tg.Update = nil
			}
			tg.Reschedule = nil
		}
	}
	on := func(kind Kind) func(*Gen) (Event, bool) {
		return func(g *Gen) (Event, bool) {
			if len(g.Jobs) == 0 {
				return Event{}, false
			}
			return Event{Kind: kind, Name: Pick(g, g.Jobs...).Name}, true
		}
	}
	cfg.Sources = append(cfg.Sources, Source{16, on(DeployPromote)}, Source{12, on(DeployFail)}, Source{5, on(DeployPause)}, Source{4, on(DeployCollect)})
	cfg.Finish = withoutCanaries
	return cfg
}

// deployment returns the job of the name, and its latest deployment when that is active and of
// the current version.
func (s *Sim) deployment(name string) (*structs.Job, *structs.Deployment) {
	j := s.Job(name)
	if j == nil {
		return nil, nil
	}
	d, err := s.State.LatestDeploymentByJobID(nil, j.Namespace, j.ID)
	s.must(err)
	if d == nil || !d.Active() || d.JobCreateIndex != j.CreateIndex || d.JobVersion != j.Version {
		return j, nil
	}
	return j, d
}

func deployPromote(s *Sim, e Event) error {
	j, d := s.deployment(e.Name)
	if d == nil || !d.RequiresPromotion() {
		return nil
	}
	eval := s.NewEval(j, structs.EvalTriggerDeploymentWatcher)
	err := s.State.UpdateDeploymentPromotion(structs.DeploymentPromoteRequestType, s.Next(), &structs.ApplyDeploymentPromoteRequest{
		DeploymentPromoteRequest: structs.DeploymentPromoteRequest{DeploymentID: d.ID, All: true}, Eval: eval,
	})
	if err != nil {
		s.tracef("  not promoted: %v", err)
		return nil // not enough canaries are healthy
	}
	s.track(eval)
	return nil
}

func deployStatus(status string) Handler {
	return func(s *Sim, e Event) error {
		j, d := s.deployment(e.Name)
		if d == nil {
			return nil
		}
		to := status
		if to == structs.DeploymentStatusPaused && d.Status == to {
			to = structs.DeploymentStatusRunning
		}
		eval := s.NewEval(j, structs.EvalTriggerDeploymentWatcher)
		if err := s.State.UpdateDeploymentStatus(structs.DeploymentStatusUpdateRequestType, s.Next(), &structs.DeploymentStatusUpdateRequest{
			DeploymentUpdate: &structs.DeploymentStatusUpdate{DeploymentID: d.ID, Status: to}, Eval: eval,
		}); err != nil {
			return err
		}
		s.track(eval)
		return nil
	}
}

func deployCollect(s *Sim, e Event) error {
	j := s.Job(e.Name)
	if j == nil {
		return nil
	}
	all, err := s.State.DeploymentsByJobID(nil, j.Namespace, j.ID, true)
	if err != nil {
		return err
	}
	runs := map[uint64]bool{}
	for _, a := range s.Cluster().LiveOf(j.Namespace, j.ID, "") {
		runs[a.Job.Version] = runs[a.Job.Version] || a.Job.CreateIndex == j.CreateIndex
	}
	var ended []string
	for _, d := range all {
		// Like the servers do (CoreScheduler.failedVersionInUse): one that failed stays as long
		// as its version is the current one, or an allocation of it runs.
		if !d.Active() && d.JobVersion != j.Version && (d.Status != structs.DeploymentStatusFailed || !runs[d.JobVersion]) {
			ended = append(ended, d.ID)
		}
	}
	if len(ended) == 0 {
		return nil
	}
	return s.State.DeleteDeployment(s.Next(), ended)
}

// withoutCanaries gives each job a version that is rolled out to the end.
func withoutCanaries(s *Sim) error {
	for _, old := range s.Cluster().Jobs {
		if old.Stop {
			continue
		}
		j := old.Copy()
		for _, tg := range j.TaskGroups {
			if tg.Update != nil {
				tg.Update.Canary = 0
			}
			tg.Tasks[0].Env["REV"] += " in the end"
		}
		j.SubmitTime = time.Now().UnixNano()
		if err := s.State.UpsertJob(structs.JobRegisterRequestType, s.Next(), nil, j); err != nil {
			return err
		}
		s.noteWork(old, s.Job(j.ID), false)
		s.Enqueue(s.NewEval(s.Job(j.ID), structs.EvalTriggerJobRegister))
	}
	s.Process(1)
	return nil
}
