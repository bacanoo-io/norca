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
// the job only because of a kept count is a warning, if the running version does
// not meet it either and the new version asks for no more than that one.

// keptCount is the count of a task group that comes from the stored job and not
// from the job file.
type keptCount struct {
	group string

	// count is the count that will be stored, fileCount that of the job file.
	count, fileCount int

	// preserved is set for PreserveCounts, scaled for a group that an enabled
	// scaling policy scales in both versions.
	preserved, scaled bool

	// more is what an allocation of the new version asks for above the stored
	// one.
	more []string
}

// keptCounts are the kept counts of a job.
type keptCounts struct {
	// groups are those whose count differs from that of the job file.
	groups []keptCount

	// running is the stored version of the job, with its counts.
	running *structs.Job

	// more is what the other groups ask for above the running version.
	more []string

	// revert is set for a job that goes back to an older version (Job.Revert),
	// for the texts: there is no job file, and no flag for the counts.
	revert bool
}

// atMostRunning reports whether the job goes on as it runs: it is not stopped, and
// no group asks for more.
func (k keptCounts) atMostRunning() bool {
	return !k.running.Stopped() && !k.asksForMore()
}

func (k keptCounts) asksForMore() bool {
	return len(k.more) > 0 || slices.ContainsFunc(k.groups, func(c keptCount) bool { return len(c.more) > 0 })
}

// withFileCounts returns the job as it would be with the counts of the job file.
func (k keptCounts) withFileCounts(job *structs.Job) *structs.Job {
	out := job.Copy()
	for _, c := range k.groups {
		out.LookupTaskGroup(c.group).Count = c.fileCount
	}
	return out
}

func (k keptCounts) String() string {
	from := "from the running job"
	if k.running != nil && k.running.Stopped() {
		from = "from the stopped job"
	}
	other := "the job file"
	if k.revert {
		other = "the version that the job goes back to"
	}
	out := make([]string, len(k.groups))
	for i, c := range k.groups {
		why := "for its scaling policy"
		if c.preserved {
			why = "with -preserve-counts"
		}
		out[i] = fmt.Sprintf("group %q keeps its count of %d %s %s, %s says %d",
			c.group, c.count, from, why, other, c.fileCount)
		if len(c.more) > 0 {
			out[i] += ", and each allocation asks for more than in the running version: " + strings.Join(c.more, ", ")
		}
	}
	return strings.Join(out, "; ")
}

// judge decides on the violations of a job with the kept counts, and gets those of
// the same job with the counts of its file, and those of the running version. What
// refuses the job in any case stays, and nothing else is named. What only the kept
// counts break becomes a warning if the running version breaks it too and the job
// asks for no more, but not a rule that could not be evaluated: nobody knows if it
// is met. reason explains a refusal that is owed to the counts.
func (k keptCounts) judge(denials, byFile, running []*admission.Violation) (refused []*admission.Violation, warnings []error, reason string) {
	find := func(in []*admission.Violation, v *admission.Violation) *admission.Violation {
		i := slices.IndexFunc(in, func(o *admission.Violation) bool { return o.Policy == v.Policy && o.Rule == v.Rule })
		if i < 0 {
			return nil
		}
		return in[i]
	}
	for _, v := range denials {
		if find(byFile, v) != nil {
			refused = append(refused, v)
		}
	}
	if len(refused) > 0 {
		return refused, nil, ""
	}

	var before runningVersion
	for _, v := range denials {
		policy := fmt.Sprintf("policy %q", v.Policy)
		switch old := find(running, v); {
		case v.Failed():
			refused = append(refused, v)
		case old == nil:
			refused = append(refused, v)
			before.meets = append(before.meets, policy)
		case old.Failed():
			refused = append(refused, v)
			before.unknown = append(before.unknown, policy)
		default:
			before.breaks = true
		}
	}
	switch {
	case !k.atMostRunning():
		return denials, nil, k.refusal("policy", before)
	case len(refused) > 0:
		before.breaks = false // those are not named
		return refused, nil, k.refusal("policy", before)
	}
	for _, v := range denials {
		warnings = append(warnings, fmt.Errorf("%v: %s", v, k.warning("policy")))
	}
	return nil, warnings, ""
}

// runningVersion is what the running version of a job does with the limits that
// refuse the new one.
type runningVersion struct {
	// meets and unknown name those that it meets, and those that could not
	// be evaluated for it.
	meets, unknown []string

	// breaks is set when there are others, which it does not meet either.
	breaks bool
}

// warning says why the job goes although limit, a policy or a quota, is not met.
func (k keptCounts) warning(limit string) string {
	var running []string
	for _, c := range k.groups {
		running = append(running, fmt.Sprintf("%d allocations of group %q", c.count, c.group))
	}
	return fmt.Sprintf("the job goes on with %s although the %s is not met, because the running version does not meet it either, and the job asks for no more than the running version: %s",
		strings.Join(running, " and "), limit, k)
}

// refusal says why the limit refuses the job, and what helps in one submission.
func (k keptCounts) refusal(limit string, before runningVersion) string {
	reasons := append([]string{k.String()}, k.more...)
	names := func(of []string) string { return strings.Join(slices.Compact(slices.Clone(of)), " and ") }
	if len(before.meets) > 0 {
		updated := "the new version"
		if k.revert {
			updated = "the version that the job goes back to"
		}
		reasons = append(reasons, fmt.Sprintf("the running version meets %s and %s does not", names(before.meets), updated))
	}
	if len(before.unknown) > 0 {
		reasons = append(reasons, names(before.unknown)+" could not be evaluated for the running version")
	}

	if k.running.Stopped() {
		reasons = append(reasons, "the job is stopped, so the allocations would all start again")
	}
	ways := append(k.waysOut(limit, before), "change the "+limit)
	return fmt.Sprintf("%s. Ways out: %s", strings.Join(reasons, "; "), strings.Join(ways, ", or "))
}

// waysOut names what helps besides a change of the limit.
func (k keptCounts) waysOut(limit string, before runningVersion) []string {
	if k.revert {
		return []string{`lower the count first with "norca job scale"`}
	}
	var help, ways []string
	if !k.running.Stopped() {
		if len(before.meets) > 0 {
			help = append(help, "keep what the "+limit+" asks for, as the running version does")
		}
		if before.breaks {
			help = append(help, "ask for no more than the running version")
		}
	}
	if len(help) > 0 {
		ways = append(ways, strings.Join(help, " and "))
	}
	var reset, instead bool
	for _, c := range k.groups {
		reset = reset || !c.preserved
		instead = instead || c.scaled
	}
	switch {
	case reset:
		ways = append(ways, "submit the job with -reset-counts to take the count of the job file")
	case instead:
		ways = append(ways, "submit the job with -reset-counts instead of -preserve-counts to take the count of the job file")
	default:
		ways = append(ways, "submit the job without -preserve-counts to take the count of the job file")
	}
	return ways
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
	case len(kept.groups) == 0 || quotaSubmitDemand(j.srv, spec, kept.withFileCounts(job)) != nil:
		return nil, structs.NewErrRPCCoded(http.StatusForbidden, exceeded.Error())
	}
	before := runningVersion{breaks: true}
	switch {
	case quotaSubmitDemand(j.srv, spec, kept.running) == nil:
		before = runningVersion{meets: []string{"the quota"}}
	case quotaSubmitIncrease(j.srv, spec, kept.running, job) != nil && !kept.asksForMore():
		// The same tasks need more when they no longer run one after the other.
		kept.more = append(kept.more, "the job as a whole asks for more of the quota than the running version")
	}
	if len(before.meets) > 0 || !kept.atMostRunning() {
		return nil, structs.NewErrRPCCodedf(http.StatusForbidden, "%v: %s", exceeded, kept.refusal("quota", before))
	}
	return fmt.Errorf("%v: %s", exceeded, kept.warning("quota")), nil
}

// keepJobCounts writes the counts that the job keeps from the stored one into it
// (keepScaledCounts), and checks the quota with them. It returns them, and the
// warning of the quota. revert is set for Job.Revert.
func (j *Job) keepJobCounts(existing, job *structs.Job, preserve, reset, revert bool) (keptCounts, error, error) {
	if preserve && reset {
		return keptCounts{}, nil, structs.NewErrRPCCoded(http.StatusBadRequest, "PreserveCounts and ResetCounts can't both be set")
	}
	kept := keepScaledCounts(existing, job, preserve, reset)
	kept.revert = revert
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
