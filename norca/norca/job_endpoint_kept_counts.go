// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/admission"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A new version of a job can keep the counts of the running job (keepScaledCounts).
// The admission policies and the quota decide on the job with these counts, as it
// will be stored. A limit that was tightened after the job was scaled up would
// then refuse every update of it until somebody scales it down. So what refuses
// the job only because of a kept count is a warning, unless the new version asks
// for more than what runs.

// keptCount is the count of a task group that comes from the stored job and not
// from the job file.
type keptCount struct {
	group string

	// count is the count that will be stored, fileCount that of the job file.
	count, fileCount int

	// preserved is set for PreserveCounts, scaled for a group that an enabled
	// scaling policy scales in both versions.
	preserved, scaled bool

	// stopped is set when the stored job is stopped: nothing runs that could go on.
	stopped bool

	// more is what an allocation of the new version asks for above the stored
	// one.
	more []string
}

// keptCounts are the kept counts of a job that differ from those of its file.
type keptCounts []keptCount

// letThrough reports whether the job may go on although a limit is not met with
// the kept counts.
func (k keptCounts) letThrough() bool {
	return !slices.ContainsFunc(k, func(c keptCount) bool { return c.stopped || len(c.more) > 0 })
}

// withFileCounts returns the job as it would be with the counts of the job file.
func (k keptCounts) withFileCounts(job *structs.Job) *structs.Job {
	out := job.Copy()
	for _, c := range k {
		out.LookupTaskGroup(c.group).Count = c.fileCount
	}
	return out
}

func (c keptCount) String() string {
	from := "from the running job"
	if c.stopped {
		from = "from the stopped job"
	}
	why := "for its scaling policy"
	if c.preserved {
		why = "with -preserve-counts"
	}
	return fmt.Sprintf("group %q keeps its count of %d %s %s, the job file says %d",
		c.group, c.count, from, why, c.fileCount)
}

func (k keptCounts) String() string {
	out := make([]string, len(k))
	for i, c := range k {
		out[i] = c.String()
	}
	return strings.Join(out, "; ")
}

// judge decides on the violations of a job with the kept counts, and gets those of
// the same job with the counts of its file. What refuses the job in any case
// stays, and nothing else is named. What only the kept counts break becomes a
// warning if the job may go on, but not a rule that could not be evaluated: nobody
// knows if it is met. reason explains a refusal that is owed to the counts.
func (k keptCounts) judge(denials, byFile []*admission.Violation) (refused []*admission.Violation, warnings []error, reason string) {
	for _, v := range denials {
		if slices.ContainsFunc(byFile, func(f *admission.Violation) bool { return f.Policy == v.Policy && f.Rule == v.Rule }) {
			refused = append(refused, v)
		}
	}
	switch {
	case len(refused) > 0:
		return refused, nil, ""
	case !k.letThrough() || slices.ContainsFunc(denials, (*admission.Violation).Failed):
		return denials, nil, k.refusal("policy")
	}
	for _, v := range denials {
		warnings = append(warnings, fmt.Errorf("%v: %s", v, k.warning("policy")))
	}
	return nil, warnings, ""
}

// warning says why the job goes although limit, a policy or a quota, is not met.
func (k keptCounts) warning(limit string) string {
	var running []string
	for _, c := range k {
		running = append(running, fmt.Sprintf("%d allocations of group %q", c.count, c.group))
	}
	return fmt.Sprintf("the job goes on with %s although the %s is not met, because it asks for no more than the running version: %s",
		strings.Join(running, " and "), limit, k)
}

// refusal says why the limit refuses the job, and what helps in one submission.
func (k keptCounts) refusal(limit string) string {
	var reasons []string
	var askLess, reset, instead, without bool
	for _, c := range k {
		reason := c.String()
		if len(c.more) > 0 {
			askLess = true
			reason += ", and each allocation asks for more than in the running version: " + strings.Join(c.more, ", ")
		}
		if c.stopped {
			reason += ", and the job is stopped, so they would all start again"
		}
		reasons = append(reasons, reason)
		switch {
		case !c.preserved:
			reset = true
		case c.scaled:
			instead = true
		default:
			without = true
		}
	}
	var ways []string
	if askLess && !k[0].stopped {
		ways = append(ways, "ask for no more than the running version")
	}
	switch {
	case reset:
		ways = append(ways, "submit the job with -reset-counts to take the count of the job file")
	case instead:
		ways = append(ways, "submit the job with -reset-counts instead of -preserve-counts to take the count of the job file")
	case without:
		ways = append(ways, "submit the job without -preserve-counts to take the count of the job file")
	}
	ways = append(ways, "change the "+limit)
	return fmt.Sprintf("%s. Ways out: %s", strings.Join(reasons, "; "), strings.Join(ways, ", or "))
}

// enforceKeptQuota checks the demand of a job with its kept counts against a quota
// that is enforced at submission. The validation of the job did it with the
// counts of the job file. It returns the warning and the refusal.
func (j *Job) enforceKeptQuota(job *structs.Job, kept keptCounts) (error, error) {
	spec, err := jobQuotaSpec(j.srv, job)
	if err != nil {
		return nil, err
	}
	exceeded := quotaSubmitDemand(j.srv, spec, job)
	switch {
	case exceeded == nil:
		return nil, nil
	case len(kept) == 0 || quotaSubmitDemand(j.srv, spec, kept.withFileCounts(job)) != nil:
		return nil, structs.NewErrRPCCoded(http.StatusForbidden, exceeded.Error())
	case !kept.letThrough():
		return nil, structs.NewErrRPCCodedf(http.StatusForbidden, "%v: %s", exceeded, kept.refusal("quota"))
	}
	return fmt.Errorf("%v: %s", exceeded, kept.warning("quota")), nil
}

// keepJobCounts writes the counts that the job keeps from the stored one into it
// (keepScaledCounts), and checks the quota with them. It returns them, and the
// warning of the quota.
func (j *Job) keepJobCounts(existing, job *structs.Job, preserve, reset bool) (keptCounts, error, error) {
	if preserve && reset {
		return nil, nil, structs.NewErrRPCCoded(http.StatusBadRequest, "PreserveCounts and ResetCounts can't both be set")
	}
	kept := keepScaledCounts(existing, job, preserve, reset)
	warning, err := j.enforceKeptQuota(job, kept)
	return kept, warning, err
}

// allocAsk is what one allocation of a task group asks for, all tasks together.
type allocAsk struct {
	cpu, cores, memory, memoryMax, disk, ports int64
	devices                                    map[string]int64
}

func newAllocAsk(tg *structs.TaskGroup) allocAsk {
	ask := allocAsk{devices: map[string]int64{}}
	addPorts := func(networks structs.Networks) {
		for _, n := range networks {
			if n != nil {
				ask.ports += int64(len(n.ReservedPorts) + len(n.DynamicPorts))
			}
		}
	}
	addPorts(tg.Networks)
	if tg.EphemeralDisk != nil {
		ask.disk = int64(tg.EphemeralDisk.SizeMB)
	}
	for _, task := range tg.Tasks {
		if task == nil || task.Resources == nil {
			continue
		}
		r := task.Resources
		ask.cpu += int64(r.CPU)
		ask.cores += int64(r.Cores)
		ask.memory += int64(r.MemoryMB)
		// Without memory_max a task gets its memory at the most.
		ask.memoryMax += int64(max(r.MemoryMaxMB, r.MemoryMB))
		addPorts(r.Networks)
		for _, d := range r.Devices {
			if d != nil {
				ask.devices[d.Name] += int64(d.Count)
			}
		}
	}
	return ask
}

// moreThan names what the group asks for above the stored one.
func (a allocAsk) moreThan(stored allocAsk) []string {
	var out []string
	add := func(format string, now, before int64) {
		if now > before {
			out = append(out, fmt.Sprintf(format, now, before))
		}
	}
	add("CPU %d MHz instead of %d MHz", a.cpu, stored.cpu)
	add("cores %d instead of %d", a.cores, stored.cores)
	add("memory %d MB instead of %d MB", a.memory, stored.memory)
	add("memory_max %d MB instead of %d MB", a.memoryMax, stored.memoryMax)
	add("disk %d MB instead of %d MB", a.disk, stored.disk)
	add("ports %d instead of %d", a.ports, stored.ports)
	for _, name := range slices.Sorted(maps.Keys(a.devices)) {
		if now, before := a.devices[name], stored.devices[name]; now > before {
			out = append(out, fmt.Sprintf("devices %q %d instead of %d", name, now, before))
		}
	}
	return out
}
