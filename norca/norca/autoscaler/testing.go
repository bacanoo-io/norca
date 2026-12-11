// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import "github.com/bacanoo-io/norca/norca/norca/metricsstore"

// This file holds the hooks the tests of the server package use to look into
// the leader's autoscaler. Nothing outside the tests calls them; they are not
// methods of Autoscaler, so its API stays what the server uses.

// TestHasReported reports whether the leader keeps values reported under
// name for the task group.
func TestHasReported(a *Autoscaler, key metricsstore.GroupKey, name string) bool {
	return a.usage.hasReported(targetKey{namespace: key.Namespace, job: key.Job, group: key.Group}, name)
}

// TestHasReportedObject is TestHasReported for a custom object.
func TestHasReportedObject(a *Autoscaler, key metricsstore.ObjectKey, name string) bool {
	return a.usage.hasReported(targetKey{kind: targetKindObject, namespace: key.Namespace, job: key.Kind, group: key.Name}, name)
}

// hasReported reports whether the collector keeps values reported under name
// for the target.
func (c *usageCollector) hasReported(key targetKey, name string) bool {
	c.l.Lock()
	defer c.l.Unlock()
	gu, ok := c.groups[key]
	if !ok {
		return false
	}
	_, ok = gu.reported[name]
	return ok
}
