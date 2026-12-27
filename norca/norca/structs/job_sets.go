// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import "slices"

// withSortedSets returns the job for a comparison: the lists whose order has no
// meaning are sorted, so that another order is no change. The job itself keeps
// the order it was written in; it is returned as it is when nothing has to be
// sorted.
func (j *Job) withSortedSets() *Job {
	if j == nil || !slices.ContainsFunc(j.sets(), func(set []string) bool { return !slices.IsSorted(set) }) {
		return j
	}
	sorted := j.Copy()
	for _, set := range sorted.sets() {
		slices.Sort(set)
	}
	return sorted
}

// sets returns the lists of the job whose order has no meaning: the mount flags
// of its volumes and the cipher suites of its gateways.
func (j *Job) sets() [][]string {
	var sets [][]string
	for _, tg := range j.TaskGroups {
		for _, volume := range tg.Volumes {
			if volume != nil && volume.MountOptions != nil {
				sets = append(sets, volume.MountOptions.MountFlags)
			}
		}
		for _, service := range tg.Services {
			if service.Connect.IsGateway() && service.Connect.Gateway.Ingress != nil && service.Connect.Gateway.Ingress.TLS != nil {
				sets = append(sets, service.Connect.Gateway.Ingress.TLS.CipherSuites)
			}
		}
	}
	return sets
}
