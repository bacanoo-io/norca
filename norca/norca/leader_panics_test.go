// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/go-hclog"
	memdb "github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/panics"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestLeaderLoops_PanicOfAPass runs the loops of the leader on a server without a
// state, on which each pass panics. A loop goes on, at the pace it has after a pass
// that failed, and ends with the leadership.
func TestLeaderLoops_PanicOfAPass(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		loop string
		run  func(s *Server, stopCh chan struct{})

		// every is the time between two passes.
		every time.Duration
	}{
		{"job_summary_metrics", (*Server).publishJobSummaryMetrics, time.Second},
		{"job_status_metrics", (*Server).publishJobStatusMetrics, time.Second},
		{"node_resync_metrics", (*Server).publishNodeResyncMetrics, time.Second},
		{"service_registration_sweep", (*Server).sweepServiceRegistrations, serviceRegistrationSweepInterval},
		{"csi_capacity", (*Server).csiCapacityLoop, csiCapacityTick},
		{"csi_volume_state", (*Server).csiVolumeStateLoop, csiVolumeStateTick},
		{"object_migration", (*Server).objectMigrationLoop, objectMigrationInterval},
		{"release_drift", (*Server).releaseLeaderLoop, releaseDriftInterval},
		{"node_scaling_kinds", (*Server).nodeScalingKindsLoop, nodeKindsRetry},
		{"secrets", (*Server).runSecretsWatcher, secretsWatcherInterval},
		{"secret_leases", (*Server).runSecretLeaseWatcher, secretLeaseWatcherInterval},
		{"operator/Broken", func(s *Server, stopCh chan struct{}) {
			(&operatorManager{srv: s, logger: s.logger}).operatorLoop(brokenOperator{}, stopCh)
		}, operatorsRetry},
		{"operator_kinds", func(s *Server, stopCh chan struct{}) {
			(&operatorManager{srv: s, logger: s.logger}).registerKinds(stopCh)
		}, operatorsRetry},
	} {
		t.Run(tc.loop, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var log bytes.Buffer
				s := &Server{
					logger:      hclog.NewInterceptLogger(&hclog.LoggerOptions{Output: &log}),
					config:      &Config{StatsCollectionInterval: time.Second},
					fsm:         &nomadFSM{},
					shutdownCtx: t.Context(),
				}
				s.releases = newReleaseManager(s, s.logger)
				stopCh, done := make(chan struct{}), make(chan struct{})
				go func() {
					defer close(done)
					tc.run(s, stopCh)
				}()

				time.Sleep(10*tc.every + tc.every/2)
				close(stopCh)
				<-done
				must.Between(t, 9, bytes.Count(log.Bytes(), []byte("loop="+tc.loop+" ")), 11, must.Sprint(log.String()))
			})
		})
	}
}

// TestSecretLeaseWatcher_PanicOfAPush checks that a push, which has a goroutine of its
// own, does not end the server, and gives its place back.
func TestSecretLeaseWatcher_PanicOfAPush(t *testing.T) {
	ci.Parallel(t)
	w := newSecretLeaseWatcher(&Server{logger: hclog.NewInterceptLogger(&hclog.LoggerOptions{Output: io.Discard})})
	_, err := w.pushInPlace(t.Context(), secretEngineKey{"default", "db"}, w.places)
	must.ErrorIs(t, err, panics.ErrPass)
	must.Zero(t, len(w.places))
}

type brokenOperator struct{}

func (brokenOperator) kinds() []*structs.ObjectKind { return []*structs.ObjectKind{{Kind: "Broken"}} }

func (brokenOperator) reconcile(memdb.WatchSet) (time.Time, error) { panic("broken") }

// panicOnceDispatcher panics at the first launch.
type panicOnceDispatcher struct {
	*MockJobEvalDispatcher
	panicked bool
}

func (d *panicOnceDispatcher) RunningChildren(job *structs.Job) (bool, error) {
	if !d.panicked {
		d.panicked = true
		panic("broken")
	}
	return d.MockJobEvalDispatcher.RunningChildren(job)
}

// TestPeriodicDispatch_PanicOfALaunch checks that the jobs after one whose launch
// panicked are launched, and that the lock of the dispatcher is free.
func TestPeriodicDispatch_PanicOfALaunch(t *testing.T) {
	ci.Parallel(t)

	synctest.Test(t, func(t *testing.T) {
		dispatcher := &panicOnceDispatcher{MockJobEvalDispatcher: NewMockJobEvalDispatcher()}
		p := NewPeriodicDispatch(testlog.HCLogger(t), dispatcher)
		p.SetEnabled(true)
		defer p.SetEnabled(false)
		first, second := testPeriodicJob(time.Now().Add(time.Minute)), testPeriodicJob(time.Now().Add(time.Minute))
		first.Periodic.ProhibitOverlap, second.Periodic.ProhibitOverlap = true, true
		must.NoError(t, p.Add(first))
		must.NoError(t, p.Add(second))

		time.Sleep(2 * time.Minute)

		must.Len(t, 2, p.Tracked())
		dispatcher.lock.Lock()
		defer dispatcher.lock.Unlock()
		must.MapLen(t, 1, dispatcher.Jobs)
	})
}
