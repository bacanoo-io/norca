// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// jobRebalanceHook warns about groups that opt in to the rebalancer
// (migrate { rebalance = true }) and would move badly or never. It only
// warns, it never refuses a job.
type jobRebalanceHook struct{}

func (jobRebalanceHook) Name() string {
	return "rebalance"
}

func (jobRebalanceHook) Validate(job *structs.Job) ([]error, error) {
	var warnings []error
	for _, tg := range job.TaskGroups {
		if !tg.AllowsRebalance() {
			continue
		}

		if tg.Count == 1 && tg.Disruption == nil {
			warnings = append(warnings, fmt.Errorf(
				"group %q: migrate.rebalance with count = 1 and no disruption budget: a rebalance stops the only allocation before its replacement runs",
				tg.Name))
		}

		for _, pin := range tg.RebalancePins() {
			warnings = append(warnings, fmt.Errorf(
				"group %q: migrate.rebalance with %s: the rebalancer never moves this group",
				tg.Name, pin))
		}
	}
	return warnings, nil
}
