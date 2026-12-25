// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"fmt"
	"strings"
	"time"
)

// Kind names what an event does. The kinds below are built in; another stage of
// the review adds its own to Config.Handlers and Config.Sources.
type Kind string

const (
	// NodeJoin registers Node, or registers it again when it is there.
	NodeJoin Kind = "node-join"
	// NodeFail sets the node Name down.
	NodeFail Kind = "node-fail"
	// NodeReturn sets the node Name ready again after it was down.
	NodeReturn Kind = "node-return"
	// NodeLeave takes the node Name out of the state, as the garbage
	// collection of nodes does.
	NodeLeave Kind = "node-leave"
	// NodeCordon makes the node Name ineligible.
	NodeCordon Kind = "node-cordon"
	// NodeUncordon makes the node Name eligible.
	NodeUncordon Kind = "node-uncordon"
	// NodeDrain drains the node Name as a drain without a deadline left
	// does: every allocation is marked for migration at once.
	NodeDrain Kind = "node-drain"
	// NodeUndrain ends the drain of the node Name and makes it eligible.
	NodeUndrain Kind = "node-undrain"

	// JobRegister registers Job, a new one or a new version.
	JobRegister Kind = "job-register"
	// JobScale sets the count of Group of the job Name to Count, without a
	// new version, as the scaling endpoint does.
	JobScale Kind = "job-scale"
	// JobStop stops the job Name; Purge also deletes it.
	JobStop Kind = "job-stop"
	// JobRerun registers the batch job Name as it is once more, and asks for all of its work.
	JobRerun Kind = "job-rerun"
	// JobForce asks for the work of the job Name that failed or was interrupted, as an
	// evaluation of the job with forced rescheduling does.
	JobForce Kind = "job-force"

	// Clients lets the clients work: a Share (in percent) of the
	// allocations starts, reports healthy, and shuts down what was stopped. Of what
	// is shut down in batch jobs, or was lost, the share Ends had ended by itself just
	// before. Of the tasks that run after the others the share Fails fails.
	Clients Kind = "clients"
	// Pass lets the time Wait pass.
	Pass Kind = "pass"
)

// Event is one step of a run. It names nodes and jobs by their spec names, and
// does nothing when they do not exist: any part of a list of events is a list
// of events, which the shortening of a failing run relies on.
type Event struct {
	Kind  Kind
	Name  string            `json:",omitempty"`
	Group string            `json:",omitempty"`
	Count int               `json:",omitempty"`
	Share int               `json:",omitempty"`
	Ends  int               `json:",omitempty"`
	Fails int               `json:",omitempty"`
	Purge bool              `json:",omitempty"`
	Wait  time.Duration     `json:",omitempty"`
	Node  *NodeSpec         `json:",omitempty"`
	Job   *JobSpec          `json:",omitempty"`
	Args  map[string]string `json:",omitempty"`

	// Hold leaves the evaluations of the event in the queue, so that they
	// are processed together with those of the next event.
	Hold bool `json:",omitempty"`

	// Workers is how many evaluations, of different jobs, take their
	// snapshot at the same time while the queue is worked off after the
	// event. 0 and 1 are one after the other.
	Workers int `json:",omitempty"`
}

func (e Event) String() string {
	var b strings.Builder
	b.WriteString(string(e.Kind))
	word := func(format string, args ...any) { fmt.Fprintf(&b, " "+format, args...) }
	switch {
	case e.Node != nil:
		word("%s", compact(e.Node))
	case e.Job != nil:
		word("%s", compact(e.Job))
	case e.Name != "":
		word("%s", e.Name)
	}
	if e.Kind == JobScale {
		word("%s to %d", e.Group, e.Count)
	}
	if e.Share != 0 {
		word("%d%%", e.Share)
	}
	if e.Ends != 0 {
		word("ends=%d%%", e.Ends)
	}
	if e.Fails != 0 {
		word("fails=%d%%", e.Fails)
	}
	if e.Purge {
		word("purge")
	}
	if e.Wait != 0 {
		word("%s", e.Wait)
	}
	for k, v := range e.Args {
		word("%s=%s", k, v)
	}
	if e.Hold {
		word("hold")
	}
	if e.Workers > 1 {
		word("workers=%d", e.Workers)
	}
	return b.String()
}

// Scenario is a whole run: what the cluster starts with, and what happens.
type Scenario struct {
	// Seed fixes the IDs and the random numbers of a run, but not the
	// order in which Go walks a map.
	Seed    uint64
	Cluster ClusterSpec
	Events  []Event
}

func (s Scenario) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "seed %d, cluster %s", s.Seed, compact(s.Cluster))
	for i, e := range s.Events {
		fmt.Fprintf(&b, "\n  %3d %s", i, e)
	}
	return b.String()
}
