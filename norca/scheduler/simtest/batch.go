// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"hash/fnv"
	"maps"
	"reflect"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// BatchRulesConfig makes the runs of BatchConfig, some jobs of them service jobs, in which
// groups have kill_exit_done, interrupted = "fail" and preemptible = false, and preemption is
// on. New versions often change only what is updated in place, and operators ask for a new
// run or for the work that failed or was interrupted.
func BatchRulesConfig() Config {
	cfg := BatchConfig()
	cfg.Preemption = true
	cfg.Shape = func(g *Gen, j *JobSpec) {
		// The type of a job does not change
		if j.Type = "batch"; j.Name == "job1" {
			j.Type = "service"
		}
		Interrupted(g, j)
		for i := range j.Groups {
			tg := &j.Groups[i]
			// Mostly the same in each version of the job
			h := fnv.New32a()
			h.Write([]byte(j.Name + tg.Name))
			rules := h.Sum32() >> 8
			if g.Chance(15) {
				rules = g.Uint32()
			}
			tg.Protected = rules%3 == 0
			tg.Hold = j.Type == "batch" && rules/3%5 < 2
			tg.Tasks[0].ExitDone = j.Type == "batch" && rules/15%2 == 0
			// A task that runs after the main one can fail when the work is done or was stopped.
			// With a sidecar the client notes its signal for the main task that has ended, too
			if rules/30%3 == 0 {
				side := TaskSpec{Name: "side", Hook: "prestart", Sidecar: true, CPU: 100, MemoryMB: 64}
				after := TaskSpec{Name: "after", Hook: "poststop", CPU: 100, MemoryMB: 64}
				tg.Tasks = append(tg.Tasks[:1:1], side, after)
			}
		}
	}
	batch := func(g *Gen) (int, bool) {
		if len(g.Jobs) == 0 {
			return 0, false
		}
		i := g.IntN(len(g.Jobs))
		return i, g.Jobs[i].Type == "batch"
	}
	cfg.Sources = append(cfg.Sources,
		Source{14, func(g *Gen) (Event, bool) {
			i, ok := batch(g)
			if !ok {
				return Event{}, false
			}
			j := clone(g.Jobs[i])
			switch tg := &j.Groups[g.IntN(len(j.Groups))]; g.IntN(5) {
			case 0, 1:
				j.Priority = Pick(g, 20, 40, 50, 60, 80)
			case 2:
				tg.Hold = !tg.Hold
			case 3:
				tg.Protected = !tg.Protected
			case 4:
				tg.Tasks[0].ExitDone = !tg.Tasks[0].ExitDone
			}
			g.Jobs[i] = j
			return Event{Kind: JobRegister, Job: &j}, true
		}},
		Source{4, func(g *Gen) (Event, bool) {
			i, ok := batch(g)
			if !ok {
				return Event{}, false
			}
			return Event{Kind: JobRerun, Name: g.Jobs[i].Name}, true
		}},
		Source{4, func(g *Gen) (Event, bool) {
			i, ok := batch(g)
			if !ok {
				return Event{}, false
			}
			return Event{Kind: JobForce, Name: g.Jobs[i].Name}, true
		}},
	)
	return cfg
}

func jobRerun(s *Sim, e Event) error {
	old := s.Job(e.Name)
	if old == nil || old.Type != structs.JobTypeBatch {
		return nil
	}
	j := old.Copy()
	j.Stop, j.SubmitTime = false, time.Now().UnixNano()
	if err := s.State.UpsertJobRerun(structs.JobRegisterRequestType, s.Next(), nil, j); err != nil {
		return err
	}
	s.noteWork(old, s.Job(e.Name), true)
	s.Enqueue(s.NewEval(s.Job(e.Name), structs.EvalTriggerJobRegister))
	return nil
}

func jobForce(s *Sim, e Event) error {
	j := s.Job(e.Name)
	if j == nil || j.Stop {
		return nil
	}
	c := s.Cluster()
	marks := map[string]*structs.DesiredTransition{}
	for _, tg := range j.TaskGroups {
		for _, a := range c.Interrupted(j, tg, nil) {
			marks[a.ID] = &structs.DesiredTransition{ForceReschedule: pointer.Of(true)}
		}
		if !tg.ReschedulePolicy.Enabled() {
			continue
		}
		for _, a := range c.LiveOrGone(j, tg.Name) {
			if a.ClientStatus == structs.AllocClientStatusFailed && a.NextAllocation == "" {
				marks[a.ID] = &structs.DesiredTransition{ForceReschedule: pointer.Of(true)}
			}
		}
	}
	eval := s.NewEval(j, structs.EvalTriggerJobRegister)
	if err := s.State.UpdateAllocsDesiredTransitions(structs.AllocUpdateDesiredTransitionRequestType, s.Next(), marks, []*structs.Evaluation{eval}); err != nil {
		return err
	}
	s.track(eval)
	return nil
}

// noteWork notes for the checker which groups have other work in the new version of the job.
// It compares what a new version of a spec can change of what a task runs with. It uses
// nothing of the comparison of the scheduler.
func (s *Sim) noteWork(before, after *structs.Job, rerun bool) {
	key := check.JobKey{Namespace: after.Namespace, ID: after.ID}
	if before == nil || before.CreateIndex != after.CreateIndex {
		s.newWork[key] = nil
	}
	noted := maps.Clone(s.newWork[key])
	if noted == nil {
		noted = map[string][]uint64{}
	}
	for _, tg := range after.TaskGroups {
		if rerun || before == nil || !reflect.DeepEqual(work(before, tg.Name), work(after, tg.Name)) {
			noted[tg.Name] = append(noted[tg.Name][:len(noted[tg.Name]):len(noted[tg.Name])], after.Version)
		}
	}
	s.newWork[key] = noted
}

// work returns what the tasks of the group run with, nil when the job has no such group.
func work(job *structs.Job, group string) []any {
	tg := job.LookupTaskGroup(group)
	if tg == nil {
		return nil
	}
	out := []any{job.Meta, tg.Networks, tg.EphemeralDisk.SizeMB}
	for _, t := range tg.Tasks {
		out = append(out, t.Name, t.Env, t.Lifecycle, t.Resources)
	}
	return out
}
