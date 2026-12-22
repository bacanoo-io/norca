// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package check

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func perNode(job *structs.Job) bool { return job.Type == "system" || job.Type == "sysbatch" }

// Counts checks a job right after one of its evaluations completed: no group
// has more live allocations than its count, a system job has at most one on
// each node, and nothing of a stopped job or of a removed group is live. It
// does not know canaries; allocations marked as such are passed over. So are
// those of a disconnected client: nobody knows whether they run.
func Counts(c *Cluster, namespace, id string) []Violation {
	var out []Violation
	job := c.Job(namespace, id)
	perGroup := map[string]int{}
	onNode := map[[2]string]int{}
	for _, a := range c.LiveOf(namespace, id, "") {
		if a.DeploymentStatus != nil && a.DeploymentStatus.Canary {
			continue
		}
		add := func(check, format string, args ...any) {
			out = append(out, Violation{Rule: RuleCount, Check: check, Namespace: namespace, Job: id, Group: a.TaskGroup,
				Node: c.nodeName(a.NodeID), Alloc: a.Name, Detail: fmt.Sprintf(format, args...)})
		}
		tg := groupOf(job, a.TaskGroup)
		if job == nil || job.Stop || tg == nil {
			add("stopped", "it is live, but its job or group is gone")
			continue
		}
		if a.ClientStatus == "unknown" {
			continue // another one runs in its place until its client is back
		}
		perGroup[a.TaskGroup]++
		key := [2]string{a.TaskGroup, a.NodeID}
		onNode[key]++
		if perNode(job) && onNode[key] == 2 {
			add("twice", "the system job has more than one allocation of the group on the node")
		}
	}
	if job == nil || perNode(job) {
		return out
	}
	for _, tg := range job.TaskGroups {
		if n := perGroup[tg.Name]; n > tg.Count {
			out = append(out, Violation{Rule: RuleCount, Check: "over", Namespace: namespace, Job: id, Group: tg.Name,
				Detail: fmt.Sprintf("%d live allocations, the count is %d", n, tg.Count)})
		}
	}
	return out
}

// Updates checks that one plan of a service job keeps to max_parallel: the
// allocations it replaces because the job changed, plus those of the running
// deployment that stay and are not healthy yet, are at most max_parallel of
// the group.
//
// A replacement counts as an update when the old allocation could have stayed:
// it was live, of an older job version, not marked for migration, not lost, on
// a node that is there and takes work. The others move whatever the update does, and
// the migrate block limits them.
func Updates(before, after *Cluster, job *structs.Job) []Violation {
	if job == nil || job.Type != "service" || job.Stop {
		return nil
	}
	is := make(map[string]*structs.Allocation, len(after.Allocs))
	replaced := map[string]bool{}
	known := make(map[string]bool, len(before.Allocs))
	for _, a := range before.Allocs {
		known[a.ID] = true
	}
	for _, a := range after.Allocs {
		is[a.ID] = a
		// One that was replaced earlier, while its client was away, is not updated now
		if a.PreviousAllocation != "" && !known[a.ID] {
			replaced[a.PreviousAllocation] = true
		}
	}
	var running *structs.Deployment
	for _, d := range before.Deployments {
		if d.Namespace == job.Namespace && d.JobID == job.ID && d.JobVersion == job.Version && d.JobCreateIndex == job.CreateIndex {
			running = d
		}
	}

	var out []Violation
	for _, tg := range job.TaskGroups {
		if tg.Update == nil || tg.Update.MaxParallel <= 0 {
			continue
		}
		updates, waiting := 0, 0
		for _, a := range before.LiveOf(job.Namespace, job.ID, tg.Name) {
			now := is[a.ID]
			n := before.Nodes[a.NodeID]
			stays := n != nil && n.Status == "ready" && n.DrainStrategy == nil &&
				(a.DesiredTransition.Migrate == nil || !*a.DesiredTransition.Migrate)
			if stays && now != nil && Live(now) && running != nil && a.DeploymentID == running.ID &&
				(a.DeploymentStatus == nil || a.DeploymentStatus.Healthy == nil || !*a.DeploymentStatus.Healthy) {
				waiting++
			}
			if stays && a.Job.Version < job.Version && now != nil && !Live(now) && now.ClientStatus != "lost" && replaced[a.ID] {
				updates++
			}
		}
		if updates > 0 && updates+waiting > tg.Update.MaxParallel {
			out = append(out, Violation{Rule: RuleUpdate, Check: "max_parallel", Namespace: job.Namespace, Job: job.ID, Group: tg.Name,
				Detail: fmt.Sprintf("%d updated in one plan while %d were not healthy yet, max_parallel is %d",
					updates, waiting, tg.Update.MaxParallel)})
		}
	}
	return out
}

// Settled checks P9 on a cluster in which nothing is left to do: every
// evaluation ran, every client reported, and the blocked evaluations were tried
// once more on this very state. Then
//
//   - each group has its count, with the names 0 to count-1, each once, all of
//     the current version of the job. A higher index may stay for a lower one that
//     failed, or that had no room before the count went down;
//   - what is missing is missing for a reason: no node can take it without
//     stopping something, and a blocked evaluation waits for the room;
//   - a system job is on every node that offers itself, or a blocked evaluation
//     waits for that node;
//   - nothing is live on a node that is gone, down or draining;
//   - no evaluation is left over.
//
// Where a sysbatch job is missing is not checked: an allocation that ended is
// not replaced, and the servers do not evaluate such a job when a node joins.
func Settled(c *Cluster) []Violation {
	var out []Violation
	for _, a := range c.Allocs {
		if !Live(a) {
			continue
		}
		if n := c.Nodes[a.NodeID]; n == nil || n.Status != "ready" || n.DrainStrategy != nil {
			out = append(out, Violation{Rule: RuleCount, Check: "node", Namespace: a.Namespace, Job: a.JobID, Group: a.TaskGroup,
				Node: c.nodeName(a.NodeID), Alloc: a.Name, Detail: "it is live on a node that is gone, down or draining"})
		}
	}
	for _, job := range c.Jobs {
		out = append(out, Counts(c, job.Namespace, job.ID)...)
		if job.Stop {
			continue
		}
		for _, tg := range job.TaskGroups {
			switch job.Type {
			case "system":
				out = append(out, c.settledSystem(job, tg)...)
			case "service", "batch":
				out = append(out, c.settledGroup(job, tg)...)
			}
		}
	}
	for _, e := range c.Evals {
		job := c.Job(e.Namespace, e.JobID)
		switch {
		case e.Status == "pending":
			out = append(out, Violation{Rule: RuleCount, Check: "evaluation", Namespace: e.Namespace, Job: e.JobID,
				Detail: fmt.Sprintf("the evaluation %s (%s) is still pending", e.ID, e.TriggeredBy)})
		case e.Status == "blocked" && (job == nil || job.Stop):
			out = append(out, Violation{Rule: RuleCount, Check: "evaluation", Namespace: e.Namespace, Job: e.JobID,
				Detail: fmt.Sprintf("the evaluation %s is blocked, but its job is stopped", e.ID)})
		}
	}
	return out
}

func (c *Cluster) blockedFor(job *structs.Job, node string) bool {
	return slices.ContainsFunc(c.Evals, func(e *structs.Evaluation) bool {
		return e.Status == "blocked" && e.Namespace == job.Namespace && e.JobID == job.ID && (node == "" || e.NodeID == node)
	})
}

func (c *Cluster) settledGroup(job *structs.Job, tg *structs.TaskGroup) []Violation {
	var out []Violation
	add := func(check, format string, args ...any) {
		out = append(out, Violation{Rule: RuleCount, Check: check, Namespace: job.Namespace, Job: job.ID, Group: tg.Name,
			Detail: fmt.Sprintf(format, args...)})
	}

	live := c.LiveOf(job.Namespace, job.ID, tg.Name)
	names := map[int]int{}
	var old, above []*structs.Allocation
	for _, a := range live {
		if a.Job.Version != job.Version {
			old = append(old, a)
		}
		index := -1
		if text, ok := strings.CutPrefix(a.Name, job.ID+"."+tg.Name+"["); ok {
			if v, err := strconv.Atoi(strings.TrimSuffix(text, "]")); err == nil {
				index = v
			}
		}
		names[index]++
		if index < 0 || index >= tg.Count {
			above = append(above, a)
		} else if names[index] == 2 {
			add("names", "%s is live more than once", a.Name)
		}
	}

	// A new allocation takes the lowest free index. When a higher one was free too, that
	// one is missing in place of the index that was left out. An index that was left out,
	// got an allocation, and lost it again is left out still.
	excused, unplaced, filled := 0, 0, 0
	for index := range tg.Count {
		switch leftOut, waits, was := c.leftOut(job, tg, index); {
		case names[index] > 0 && was:
			filled++
		case names[index] == 0 && (leftOut || waits && was):
			excused++
		case names[index] == 0 && waits:
			unplaced++
		}
	}
	excused += min(unplaced, filled)
	for _, a := range above[min(excused, len(above)):] {
		add("index", "%s is live, the count is %d", a.Name, tg.Count)
	}

	finished, gaveUp := c.done(job, tg)
	if missing := tg.Count - len(live) - finished - gaveUp; missing > 0 {
		if !c.blockedFor(job, "") {
			add("forgotten", "%d of %d allocations are missing and no evaluation waits", missing, tg.Count)
		}
		if nodes := c.Fits(job, tg.Name); len(nodes) > 0 {
			add("unplaced", "%d of %d allocations are missing, but they fit on %s", missing, tg.Count, strings.Join(nodes, ", "))
		}
	}
	// What is missing is unavailable already, and counts against
	// max_parallel like an update that is under way
	held := tg.Update != nil && tg.Update.MaxParallel > 0 && tg.Count-len(live) >= tg.Update.MaxParallel
	if len(old) > 0 && !held {
		if !c.blockedFor(job, "") {
			add("outdated", "%d of %d allocations are of an older version and no evaluation waits", len(old), tg.Count)
		}
		for _, a := range old {
			for _, n := range c.sortedNodes() {
				if c.refusal(n, job, tg, ignored{a.ID: true}) == "" {
					add("outdated", "%s has the version %d instead of %d, but its replacement fits on %s", a.Name, a.Job.Version, job.Version, n.Name)
					break
				}
			}
		}
	}
	return out
}

// leftOut returns whether an index of the group may be missing while a higher one
// is live: its last allocation failed and was stopped as one too many, it did its work
// in an older version of a batch job, or it was lost, preempted or had to migrate before the job
// changed, when nothing could replace it. Or it had none when the job changed. waits is
// whether the last allocation went in this way and has no replacement, and was
// whether the index was missing in this way before it got its last allocation.
func (c *Cluster) leftOut(job *structs.Job, tg *structs.TaskGroup, index int) (leftOut, waits, was bool) {
	var last *structs.Allocation
	never := c.Stopped[job.Namespace+"/"+structs.AllocName(job.ID, tg.Name, uint(index))]
	was = never
	for _, a := range c.Allocs {
		if a.Namespace == job.Namespace && a.JobID == job.ID && a.TaskGroup == tg.Name && int(a.Index()) == index {
			was = was || c.Stopped[a.ID]
			if last == nil || a.CreateIndex > last.CreateIndex {
				last, a = a, last
			}
			// What finished in an older version gets another one only when there is room,
			// and what failed and was stopped as one too many when one is missing
			was = was || a != nil && a.NextAllocation == "" &&
				(a.ClientStatus == "complete" && a.DesiredStatus == "run" && !sameVersion(a, job) || a.ClientStatus == "failed")
		}
	}
	if last == nil {
		return never, false, was
	}
	waits = WentWithout(last)
	leftOut = last.ClientStatus == "failed" || last.ClientStatus == "complete" && !sameVersion(last, job) || c.Stopped[last.ID]
	return leftOut, waits, was
}

// Unwatched is a node on which a group of a system job is missing, or old, while
// no evaluation waits for the node.
type Unwatched struct{ Group, Node, Why string }

// Missing returns the nodes a system job should be on some day, but which no
// evaluation of it watches. It returns nothing for other jobs.
func Missing(c *Cluster, namespace, id string) []Unwatched {
	job := c.Job(namespace, id)
	if job == nil || job.Stop || job.Type != "system" {
		return nil
	}
	var out []Unwatched
	for _, tg := range job.TaskGroups {
		for _, n := range c.sortedNodes() {
			if offers(n, job, tg) != "" || !equipped(n, tg) || c.blockedFor(job, n.ID) {
				continue
			}
			skip, current := ignored{}, false
			for _, a := range c.LiveOf(namespace, id, tg.Name) {
				if a.NodeID == n.ID {
					skip[a.ID] = true
					current = current || a.Job.Version == job.Version
				}
			}
			if current {
				continue
			}
			if why := c.refusal(n, job, tg, skip); why != "" {
				out = append(out, Unwatched{tg.Name, n.Name, why})
			}
		}
	}
	return out
}

func (c *Cluster) settledSystem(job *structs.Job, tg *structs.TaskGroup) []Violation {
	var out []Violation
	for _, n := range c.sortedNodes() {
		// A node that does not even have the devices is like one that a
		// constraint refuses: it is evaluated again when the node changes
		if offers(n, job, tg) != "" || !equipped(n, tg) {
			continue
		}
		var mine []*structs.Allocation
		for _, a := range c.LiveOf(job.Namespace, job.ID, tg.Name) {
			if a.NodeID == n.ID {
				mine = append(mine, a)
			}
		}
		add := func(check, format string, args ...any) {
			out = append(out, Violation{Rule: RuleCount, Check: check, Namespace: job.Namespace, Job: job.ID, Group: tg.Name,
				Node: n.Name, Detail: fmt.Sprintf(format, args...)})
		}
		skip := ignored{}
		what := "missing"
		if len(mine) > 0 {
			if mine[0].Job.Version == job.Version {
				continue
			}
			skip[mine[0].ID] = true
			what = "outdated"
		}
		switch why := c.refusal(n, job, tg, skip); {
		case why == "":
			add("unplaced", "the allocation is %s, but it fits", what)
		case strings.HasPrefix(why, "no room"), strings.HasPrefix(why, "quota"):
			if !c.blockedFor(job, n.ID) {
				add("forgotten", "the allocation is %s (%s) and no evaluation waits for the node", what, why)
			}
		}
	}
	return out
}
