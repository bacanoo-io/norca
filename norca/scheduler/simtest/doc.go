// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package simtest is the test harness of the review of the scheduler. Only tests
// use it. It has four parts, which can be used alone:
//
//   - Gen makes random nodes and jobs, Generate a random list of events, and
//     NewState a random cluster with allocations that no scheduler placed.
//   - Runner runs a list of events with the real schedulers, the real function
//     of the plan applier and the real state store with its quota accounting.
//     There is no network, no Raft and no goroutine of a server.
//   - The package check looks at the result. It shares no code with the
//     scheduler.
//   - Shrink makes a failing list of events short.
//
// The functions in props.go check single formulas, without a simulation.
//
// # Running it
//
// The tests are in the server package, because the plan applier is not
// exported: TestSchedulerSimulation in norca/scheduler_simulation_test.go. That
// file names the variables of the environment that repeat a seed, or run random
// seeds for a time. A failure prints the seed, the short list of events as JSON
// and a trace.
//
// A seed fixes the events, the IDs, the clock and the random numbers, but not
// the order in which Go walks a map. A defect that depends on it (P1) may need
// several runs of the same seed to show again.
//
// # The state is read only
//
// The scheduler gets pointers to the objects that the state store holds, and all
// other readers get the same ones. After each evaluation the runner compares the
// objects of the state it saw with those before (scheduler.StateGuard), and
// reports each one that changed (rule read-only).
//
// # Time
//
// Each run is in a bubble of testing/synctest: time.Now returns the time of the
// simulation everywhere, also in the code under test, and time passes only
// through the event Pass, a wait for a delayed evaluation, or the few
// milliseconds between events.
//
// # Adding events and checks
//
// A stage adds a Kind of its own with a Handler in Config.Handlers and a Source
// in Config.Sources that makes such events, and a Check in Config.Checks that
// runs after each event. The values of an event go into Event.Args. A handler
// does to Sim.State what the endpoint or the leader does, takes its indexes from
// Sim.Next, and queues evaluations with Sim.Enqueue. It must do nothing when the
// node or job of the event does not exist, or the shortening does not work. An
// entry in Config.Handlers also replaces a built-in event.
//
// # Open findings
//
// OpenFindings lists the known defects that are not fixed. A violation that one
// of them explains is counted in Report.Known and does not fail the run. The
// rules of the checker stay as they are.
//
// # What is not made yet
//
// Of the jobs: gates, auto_promote, auto_revert, progress deadlines
// that pass, an update block together with limited rescheduling, volumes and
// CSI, networks of tasks, groups with a bridge network, more than one address
// or host network on a node, constraints and affinities on devices, mixed
// device models,
// memory_max and memory oversubscription, regexp, version and semver
// constraints, distinct_hosts and distinct_property on system jobs, periodic
// and parameterized jobs.
//
// Of the events: a change of a quota or of the configuration of the scheduler while the
// cluster runs. Canaries, and deployments that are promoted, paused, failed or collected, are
// only in the runs of CanaryConfig. Clients that disconnect
// and allocations that fail and finish are only in the runs of InterruptConfig and of those
// made from it, a forced rescheduling and a new run of a batch job in those of
// BatchRulesConfig. Only in those of CutOffConfig can a client be cut off before the servers
// notice, be back for one heartbeat while a scheduler plans, and miss a change of its job.
//
// Of the servers: the evaluation broker, the tracker of blocked evaluations, the
// drainer, the deployment watcher and the garbage collection. The simulation
// does in a few lines what they are meant to do: it never loses an unblock, and
// a drain marks all allocations of the node at once.
package simtest
