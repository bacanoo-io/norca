// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"crypto/md5"
	"fmt"
)

// The CheckMode of a Nomad check is either Healthiness or Readiness.
type CheckMode string

const (
	// A Healthiness check is useful in the context of ensuring a service
	// is capable of performing its duties. This is an indicator that a check's
	// on_update configuration is set to "check_result", implying that Deployments
	// will not move forward while the check is failing.
	Healthiness CheckMode = "healthiness"

	// A Readiness check is useful in the context of ensuring a service
	// should be performing its duties (regardless of healthiness). This is an
	// indicator that the check's on_update configuration is set to "ignore",
	// implying that Deployments will move forward regardless if the check is
	// failing.
	Readiness CheckMode = "readiness"
)

// GetCheckMode determines whether the check is readiness or healthiness.
func GetCheckMode(c *ServiceCheck) CheckMode {
	if c != nil && c.OnUpdate == OnUpdateIgnore {
		return Readiness
	}
	return Healthiness
}

// An CheckID is unique to a check.
type CheckID string

// A CheckQueryResult represents the outcome of a single execution of a Nomad service
// check. It records the result, the output, and when the execution took place.
// Advanced check math (e.g. success_before_passing) are left to the calling
// context.
type CheckQueryResult struct {
	ID         CheckID
	Mode       CheckMode
	Status     CheckStatus
	StatusCode int `json:",omitempty"`
	Output     string
	Timestamp  int64

	// Role is the role of the check (startup, readiness, liveness), empty if
	// the check has no role.
	Role string `json:",omitempty"`

	// check coordinates
	Group   string
	Task    string `json:",omitempty"`
	Service string
	Check   string
}

func (r *CheckQueryResult) String() string {
	return fmt.Sprintf("(%s %s %s %v)", r.ID, r.Mode, r.Status, r.Timestamp)
}

// A CheckStatus is the result of executing a check. The status of a query is
// ternary - success, failure, or pending (not yet executed). Deployments treat
// pending and failure as the same - a deployment does not continue until a check
// is passing (unless on_update=ignore).
type CheckStatus string

const (
	CheckSuccess CheckStatus = "success"
	CheckFailure CheckStatus = "failure"
	CheckPending CheckStatus = "pending"
)

// NomadCheckID returns the ID of a check that the client executes. It is unique
// in the group: checks of two services may have the same name and settings, and
// run against the ports of their services.
//
// The service and the check must be interpolated. The settings that are not part
// of the ID, such as the header, can change while the result of the check stays.
func NomadCheckID(allocID, group string, s *Service, c *ServiceCheck) CheckID {
	h := fieldHash{md5.New()}
	h.text(allocID)
	h.text(group)
	h.text(s.TaskName)
	h.text(s.Name)
	h.text(s.PortLabel)
	h.text(c.TaskName)
	h.text(c.Name)
	h.text(c.Type)
	h.text(c.PortLabel)
	h.text(c.OnUpdate)
	h.text(c.AddressMode)
	h.text(c.Interval.String())
	h.text(c.Timeout.String())
	h.text(c.Protocol)
	h.text(c.Path)
	h.text(c.Method)
	h.text(c.Role)
	return CheckID(fmt.Sprintf("%x", h.Sum(nil)))
}
