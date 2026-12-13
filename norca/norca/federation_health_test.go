// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/hashicorp/go-hclog"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/shoenig/test/must"
)

// federationHealthLogger is a logger at debug level into logs.
func federationHealthLogger(logs *syncBuffer) hclog.Logger {
	return hclog.New(&hclog.LoggerOptions{Name: "server", Level: hclog.Debug, Output: logs})
}

// TestFederationHealth_Mirror checks the states of a mirror over successive
// passes: an error code, stalled (a lag whose last sequence stays the same
// for federationStallPasses passes), or ok. Only a change of state is logged,
// a Warn for a state other than ok and an Info for the way back, and the
// account is read only for a Warn.
func TestFederationHealth_Mirror(t *testing.T) {
	ci.Parallel(t)

	const stream = bus.FederationPackagesStream
	info := func(lag, last uint64, code jetstream.ErrorCode) *jetstream.StreamInfo {
		si := &jetstream.StreamInfo{
			Config: jetstream.StreamConfig{Name: stream},
			State:  jetstream.StreamState{LastSeq: last},
			Mirror: &jetstream.StreamSourceInfo{Name: stream, Lag: lag},
		}
		if code != 0 {
			si.Mirror.Error = &jetstream.APIError{Code: 500, ErrorCode: code, Description: "mirror consumer setup failed"}
		}
		return si
	}
	type step struct {
		info         *jetstream.StreamInfo
		warns, infos int
	}
	const margin = 1 << 20
	for _, tt := range []struct {
		name         string
		store        uint64
		steps        []step
		remedy       string
		accountReads int
	}{
		{
			name: "an error, the same error, another error, then ok",
			steps: []step{
				{info(0, 7, 10029), 1, 0},
				{info(0, 7, 10029), 1, 0},
				{info(0, 7, 10077), 2, 0},
				{info(0, 7, 0), 2, 1},
			},
			remedy:       "check the link and the source region",
			accountReads: 2,
		},
		{
			name: "a lag with the same last sequence warns on the third pass",
			steps: []step{
				{info(5, 10, 0), 0, 0},
				{info(5, 10, 0), 0, 0},
				{info(5, 10, 0), 1, 0},
				{info(5, 10, 0), 1, 0},
			},
			remedy:       "check the link and the source region",
			accountReads: 1,
		},
		{
			name:  "a stall within the largest message of the account limit names the limit",
			store: 16<<20 - 100,
			steps: []step{
				{info(5, 10, 0), 0, 0},
				{info(5, 10, 0), 0, 0},
				{info(5, 10, 0), 1, 0},
			},
			remedy:       "bus.federation_max_bytes",
			accountReads: 1,
		},
		{
			name: "a stalled mirror that moves now and then stays stalled until it moves on three passes",
			steps: []step{
				{info(5, 10, 0), 0, 0},
				{info(5, 10, 0), 0, 0},
				{info(5, 10, 0), 1, 0},
				{info(4, 11, 0), 1, 0},
				{info(4, 11, 0), 1, 0},
				{info(3, 12, 0), 1, 0},
				{info(2, 13, 0), 1, 0},
				{info(1, 14, 0), 1, 1},
			},
			remedy:       "check the link and the source region",
			accountReads: 1,
		},
		{
			name: "a stalled mirror that catches up is ok at once",
			steps: []step{
				{info(5, 10, 0), 0, 0},
				{info(5, 10, 0), 0, 0},
				{info(5, 10, 0), 1, 0},
				{info(0, 15, 0), 1, 1},
			},
			remedy:       "check the link and the source region",
			accountReads: 1,
		},
		{
			name: "a lag with a growing last sequence never warns",
			steps: []step{
				{info(5, 10, 0), 0, 0},
				{info(5, 11, 0), 0, 0},
				{info(5, 12, 0), 0, 0},
				{info(5, 13, 0), 0, 0},
				{info(5, 14, 0), 0, 0},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := &syncBuffer{}
			logger := federationHealthLogger(logs)
			h := newFederationHealth()
			reads := 0
			account := func() (*jetstream.AccountInfo, error) {
				reads++
				return &jetstream.AccountInfo{Tier: jetstream.Tier{
					Store:  tt.store,
					Limits: jetstream.AccountLimits{MaxStore: 16 << 20},
				}}, nil
			}
			for i, st := range tt.steps {
				h.mirror(logger, st.info, account, margin)
				must.Eq(t, st.warns, federationLogLines(logs, "[WARN]", "stream="+stream),
					must.Sprintf("Warns after pass %d:\n%s", i+1, logs.String()))
				must.Eq(t, st.infos, federationLogLines(logs, "[INFO]", "stream="+stream),
					must.Sprintf("Infos after pass %d:\n%s", i+1, logs.String()))
			}
			must.Eq(t, tt.accountReads, reads, must.Sprint("reads of the account"))
			if tt.remedy != "" {
				must.Eq(t, federationLogLines(logs, "[WARN]", "stream="+stream),
					federationLogLines(logs, "[WARN]", "stream="+stream, tt.remedy),
					must.Sprintf("a Warn without %q:\n%s", tt.remedy, logs.String()))
			}
		})
	}
}

// TestFederationHealth_Durable checks that a durable with messages pending
// whose ack floor stays the same for federationStallPasses passes is stuck,
// logged once at Warn with its region, and back to ok once at Info.
func TestFederationHealth_Durable(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	logger := federationHealthLogger(logs)
	h := newFederationHealth()
	stream := bus.FederationCapacityStream("eu")
	info := func(pending uint64, ackPending int, floor uint64) *jetstream.ConsumerInfo {
		return &jetstream.ConsumerInfo{
			Stream: stream, Name: "FEDM_eu_us",
			NumPending: pending, NumAckPending: ackPending,
			AckFloor: jetstream.SequenceInfo{Stream: floor},
		}
	}
	for i, st := range []struct {
		info         *jetstream.ConsumerInfo
		warns, infos int
	}{
		{info(0, 0, 0), 0, 0},
		{info(1, 0, 0), 0, 0},
		{info(1, 0, 0), 0, 0},
		{info(0, 1, 0), 1, 0},
		{info(1, 0, 0), 1, 0},
		{info(0, 0, 1), 1, 1},
		// Pending, but the ack floor moves on every pass.
		{info(1, 0, 2), 1, 1},
		{info(1, 0, 3), 1, 1},
		{info(1, 0, 4), 1, 1},
		{info(1, 0, 5), 1, 1},
	} {
		h.durable(logger, stream, "us", st.info)
		must.Eq(t, st.warns, federationLogLines(logs, "[WARN]", "consumer=FEDM_eu_us"),
			must.Sprintf("Warns after pass %d:\n%s", i+1, logs.String()))
		must.Eq(t, st.infos, federationLogLines(logs, "[INFO]", "consumer=FEDM_eu_us"),
			must.Sprintf("Infos after pass %d:\n%s", i+1, logs.String()))
	}
	must.Eq(t, 1, federationLogLines(logs, "[WARN]", "the durable is kept", "us leaves the region list"))
}

// TestFederationHealth_Loss checks when a loss counts and the rate of the
// heal. A loss counts only when federationLossPasses passes in a row find the
// same subjects missing; other subjects, or a pass with none, start the count
// again. A loss that counts heals once per mirror per federationHealInterval,
// each with one Warn; the interval starts only with rebuilt, which the caller
// runs once its delete succeeded. Inside the interval nothing is healed, and
// a loss is logged once: the first one that counts after the heal, then each
// change of the missing subjects; a pass with none starts over.
func TestFederationHealth_Loss(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	logger := federationHealthLogger(logs)
	h := newFederationHealth()
	const stream = bus.FederationPackagesStream
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	warns := func() int { return federationLogLines(logs, "[WARN]", "stream="+stream) }
	heals := func() int { return federationLogLines(logs, "[WARN]", "stream="+stream, "rebuilding it") }
	a := []string{"$O.fed-packages.C.a"}
	b := []string{"$O.fed-packages.C.a", "$O.fed-packages.C.b"}
	c := []string{"$O.fed-packages.C.c"}

	// One pass is not enough; a pass with none, or with other subjects,
	// starts the count again.
	must.False(t, h.loss(logger, stream, a, at(0)))
	must.False(t, h.loss(logger, stream, nil, at(time.Second)))
	must.False(t, h.loss(logger, stream, a, at(2*time.Second)))
	must.False(t, h.loss(logger, stream, c, at(3*time.Second)))
	must.Eq(t, 0, warns())
	must.False(t, h.loss(logger, stream, a, at(4*time.Second)))
	must.True(t, h.loss(logger, stream, a, at(5*time.Second)))
	must.Eq(t, 1, warns())
	// The answer records nothing: a delete that failed is tried again on the
	// next pass. The caller records the rebuild once its delete succeeded.
	must.True(t, h.loss(logger, stream, a, at(6*time.Second)))
	must.Eq(t, 2, warns())
	must.Eq(t, 2, heals())
	h.rebuilt(stream, at(6*time.Second))
	// The mirror made again lacks a message in two passes: no second heal,
	// one Warn.
	must.False(t, h.loss(logger, stream, a, at(time.Minute)))
	must.Eq(t, 2, warns())
	must.False(t, h.loss(logger, stream, a, at(70*time.Second)))
	must.Eq(t, 3, warns())
	must.False(t, h.loss(logger, stream, a, at(90*time.Second)))
	must.Eq(t, 3, warns())
	// None, then a new loss inside the interval: one Warn, no heal.
	must.False(t, h.loss(logger, stream, nil, at(2*time.Minute)))
	must.False(t, h.loss(logger, stream, a, at(3*time.Minute)))
	must.False(t, h.loss(logger, stream, a, at(3*time.Minute+time.Second)))
	must.Eq(t, 4, warns())
	must.False(t, h.loss(logger, stream, a, at(4*time.Minute)))
	must.Eq(t, 4, warns())
	must.False(t, h.loss(logger, stream, b, at(5*time.Minute)))
	must.False(t, h.loss(logger, stream, b, at(5*time.Minute+time.Second)))
	must.Eq(t, 5, warns())
	must.Eq(t, 2, heals())
	// Past the interval the loss heals again once it counts.
	late := federationHealInterval + time.Minute
	must.False(t, h.loss(logger, stream, c, at(late)))
	must.False(t, h.loss(logger, stream, b, at(late+time.Second)))
	must.True(t, h.loss(logger, stream, b, at(late+2*time.Second)))
	must.Eq(t, 6, warns())
	must.Eq(t, 3, heals())
	// Another mirror has its own count and interval.
	other := bus.FederationCapacityStream("eu")
	must.False(t, h.loss(logger, other, a, at(late+3*time.Second)))
	must.True(t, h.loss(logger, other, a, at(late+4*time.Second)))
}

// A mirror kept from a rebuild for objects only it holds is logged once per
// change of those objects, and again after a pass that did not keep it.
func TestFederationHealth_LossHeld(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	logger := federationHealthLogger(logs)
	h := newFederationHealth()
	const stream = bus.FederationPackagesStream
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	held := func() int { return federationLogLines(logs, "[WARN]", "stream="+stream, "it is kept as it is") }
	missing := []string{"$O.fed-packages.C.a"}

	h.lossHeld(logger, stream, []string{"e1.v1"}, 1)
	h.lossHeld(logger, stream, []string{"e1.v1"}, 1)
	must.Eq(t, 1, held())
	h.lossHeld(logger, stream, []string{"e1.v1", "e1.v2"}, 1)
	must.Eq(t, 2, held())
	// A pass that counts the loss, or finds none, ends it.
	must.False(t, h.loss(logger, stream, missing, t0))
	h.lossHeld(logger, stream, []string{"e1.v1", "e1.v2"}, 1)
	must.Eq(t, 3, held())
	must.False(t, h.loss(logger, stream, nil, t0.Add(time.Second)))
	h.lossHeld(logger, stream, []string{"e1.v1", "e1.v2"}, 1)
	must.Eq(t, 4, held())
	// Keeping the mirror does not start the count of a loss again.
	must.False(t, h.loss(logger, stream, missing, t0.Add(2*time.Second)))
	h.lossHeld(logger, stream, []string{"e1.v1"}, 1)
	must.True(t, h.loss(logger, stream, missing, t0.Add(3*time.Second)))
}

// The mirror is damaged in the current version when it lacks the meta of the
// object current names, or a chunk under the NUID its meta records.
func TestFederationCurrentDamaged(t *testing.T) {
	ci.Parallel(t)

	view := federationKeepView{current: "current", nuids: map[string]string{"current": "nc", "other": "no"}}
	for _, tc := range []struct {
		name    string
		view    federationKeepView
		missing []string
		want    bool
	}{
		{name: "a chunk of current", view: view, missing: []string{federationChunkSubject("no"), federationChunkSubject("nc")}, want: true},
		{name: "the meta of current", view: view, missing: []string{federationMetaSubject("current")}, want: true},
		{name: "another object", view: view, missing: []string{federationChunkSubject("no"), federationMetaSubject("other")}},
		{name: "no current", view: federationKeepView{nuids: view.nuids}, missing: []string{federationChunkSubject("nc"), federationMetaSubject("")}},
		{name: "nothing missing", view: view},
	} {
		t.Run(tc.name, func(t *testing.T) {
			must.Eq(t, tc.want, federationCurrentDamaged(tc.missing, tc.view))
		})
	}
}

// The objects only the mirror holds are those the region keeps whose meta,
// or some chunk, the source holds no more.
func TestFederationObjectsOnlyHere(t *testing.T) {
	ci.Parallel(t)

	meta := federationMetaSubject
	chunks := federationChunkSubject
	mirrored := map[string]uint64{
		meta("pinned"): 1, chunks("np"): 3,
		meta("current"): 1, chunks("nc"): 2,
		meta("other"): 1, chunks("no"): 1,
	}
	nuids := map[string]string{"pinned": "np", "current": "nc", "other": "no"}
	for _, tc := range []struct {
		name string
		src  map[string]uint64
		keep []string
		want []string
	}{
		{name: "the source holds all", keep: []string{"pinned", "current"},
			src: map[string]uint64{meta("pinned"): 1, chunks("np"): 3, meta("current"): 1, chunks("nc"): 2}},
		{name: "the source pruned the pinned object", keep: []string{"pinned", "current", ""},
			src: map[string]uint64{meta("current"): 1, chunks("nc"): 2}, want: []string{"pinned"}},
		{name: "the source holds fewer chunks", keep: []string{"current", "pinned"},
			src:  map[string]uint64{meta("pinned"): 1, chunks("np"): 2, meta("current"): 1, chunks("nc"): 1},
			want: []string{"current", "pinned"}},
		{name: "an object the region does not keep", keep: []string{"current"},
			src: map[string]uint64{meta("current"): 1, chunks("nc"): 2}},
		{name: "a kept object the mirror lacks too", keep: []string{"gone", "pinned", "pinned"},
			src: map[string]uint64{chunks("np"): 3}, want: []string{"pinned"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := federationObjectsOnlyHere(tc.src, mirrored, federationKeepView{keep: tc.keep, nuids: nuids})
			must.Eq(t, tc.want, got)
		})
	}
}

// TestFederationHealth_Forget checks that the states of mirrors and durables
// that are no longer wanted are dropped, and the wanted ones kept.
func TestFederationHealth_Forget(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	logger := federationHealthLogger(logs)
	h := newFederationHealth()
	account := func() (*jetstream.AccountInfo, error) { return &jetstream.AccountInfo{}, nil }
	stalled := func(name string) *jetstream.StreamInfo {
		return &jetstream.StreamInfo{
			Config: jetstream.StreamConfig{Name: name},
			State:  jetstream.StreamState{LastSeq: 3},
			Mirror: &jetstream.StreamSourceInfo{Name: name, Lag: 1},
		}
	}
	kept, dropped := bus.FederationCapacityStream("us"), bus.FederationCapacityStream("ap")
	for range federationStallPasses {
		h.mirror(logger, stalled(kept), account, 0)
		h.mirror(logger, stalled(dropped), account, 0)
	}
	must.Eq(t, 2, federationLogLines(logs, "[WARN]", "stalled"))
	h.forget(map[string]bool{kept: true}, nil)
	// The kept mirror is still stalled: nothing new. The dropped one starts
	// over: it warns again only after federationStallPasses passes.
	for range federationStallPasses - 1 {
		h.mirror(logger, stalled(kept), account, 0)
		h.mirror(logger, stalled(dropped), account, 0)
	}
	must.Eq(t, 2, federationLogLines(logs, "[WARN]", "stalled"))
	h.mirror(logger, stalled(dropped), account, 0)
	must.Eq(t, 3, federationLogLines(logs, "[WARN]", "stalled"))
}

// TestFederationHealth_LossRecordedHeal checks that the heal time recorded on
// a mirror holds for a health that did not heal it, as a new leader's: a loss
// inside federationHealInterval of the recorded time is kept, with one Warn
// that names the interval; past it, the loss heals. A recorded time later
// than now is not used.
func TestFederationHealth_LossRecordedHeal(t *testing.T) {
	ci.Parallel(t)

	stream := bus.FederationCapacityStream("eu")
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	a := []string{bus.FederationCapacitySubject("eu")}
	for _, tt := range []struct {
		name     string
		recorded time.Time
		now      time.Time
		heal     bool
	}{
		{"inside the interval", t0, t0.Add(time.Minute), false},
		{"past the interval", t0, t0.Add(federationHealInterval + time.Second), true},
		{"later than now", t0.Add(time.Hour), t0, true},
		{"none", time.Time{}, t0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := &syncBuffer{}
			logger := federationHealthLogger(logs)
			h := newFederationHealth()
			h.noteHeal(stream, tt.recorded, tt.now)
			must.False(t, h.loss(logger, stream, a, tt.now))
			h.noteHeal(stream, tt.recorded, tt.now.Add(time.Second))
			must.Eq(t, tt.heal, h.loss(logger, stream, a, tt.now.Add(time.Second)))
			if tt.heal {
				must.Eq(t, 1, federationLogLines(logs, "[WARN]", "stream="+stream, "rebuilding it"))
				return
			}
			must.Eq(t, 1, federationLogLines(logs, "[WARN]", "stream="+stream, "kept as it is",
				"heal_interval="+federationHealInterval.String()))
			must.Eq(t, 0, federationLogLines(logs, "rebuilding it"))
		})
	}
}

// TestFederationHealth_HealedWithin checks the time of the last rebuild that
// a mirror made again gets: the one this health made or noted, while it is
// inside federationHealInterval; none past it, none for a time later than
// now, none for a mirror never rebuilt.
func TestFederationHealth_HealedWithin(t *testing.T) {
	ci.Parallel(t)

	stream := bus.FederationCapacityStream("eu")
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name   string
		healed time.Time
		now    time.Time
		want   time.Time
	}{
		{"inside the interval", t0, t0.Add(time.Minute), t0},
		{"at the end of the interval", t0, t0.Add(federationHealInterval), time.Time{}},
		{"past the interval", t0, t0.Add(federationHealInterval + time.Second), time.Time{}},
		{"later than now", t0.Add(time.Minute), t0, time.Time{}},
		{"none", time.Time{}, t0, time.Time{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newFederationHealth()
			if !tt.healed.IsZero() {
				h.losses[stream] = &federationLossState{healed: tt.healed}
			}
			must.Eq(t, tt.want, h.healedWithin(stream, tt.now))
			must.Eq(t, time.Time{}, h.healedWithin(bus.FederationCapacityStream("us"), tt.now))
		})
	}
}

// TestFederationHealth_LossUnchecked checks that a pass that did not check a
// mirror for loss starts its count again, as one that found none: the same
// loss found before and after such a pass counts once, not twice. A mirror
// the pass checked keeps its count.
func TestFederationHealth_LossUnchecked(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	logger := federationHealthLogger(logs)
	h := newFederationHealth()
	skipped, checked := bus.FederationCapacityStream("eu"), bus.FederationRegistryStream("eu")
	a := []string{"subject.a"}
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	must.False(t, h.loss(logger, skipped, a, t0))
	must.False(t, h.loss(logger, checked, a, t0))
	h.lossUnchecked(map[string]bool{checked: true})
	must.False(t, h.loss(logger, skipped, a, t0.Add(time.Second)))
	must.True(t, h.loss(logger, checked, a, t0.Add(time.Second)))
	must.True(t, h.loss(logger, skipped, a, t0.Add(2*time.Second)))
}

// TestFederationHealth_Reset checks that a reset health, as a leader's that
// starts its loops, has seen nothing: a mirror lagging at the same sequence,
// a durable without progress and a loss all count from the start again.
func TestFederationHealth_Reset(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	logger := federationHealthLogger(logs)
	h := newFederationHealth()
	stream := bus.FederationCapacityStream("eu")
	account := func() (*jetstream.AccountInfo, error) { return &jetstream.AccountInfo{}, nil }
	stalled := &jetstream.StreamInfo{
		Config: jetstream.StreamConfig{Name: stream},
		State:  jetstream.StreamState{LastSeq: 3},
		Mirror: &jetstream.StreamSourceInfo{Name: stream, Lag: 1},
	}
	stuck := &jetstream.ConsumerInfo{Name: bus.FederationMirrorConsumer("us", "eu"), NumPending: 1}
	a := []string{"subject.a"}
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	for range federationStallPasses - 1 {
		h.mirror(logger, stalled, account, 0)
		h.durable(logger, bus.FederationCapacityStream("us"), "eu", stuck)
	}
	must.False(t, h.loss(logger, stream, a, t0))
	h.reset()
	h.mirror(logger, stalled, account, 0)
	h.durable(logger, bus.FederationCapacityStream("us"), "eu", stuck)
	must.False(t, h.loss(logger, stream, a, t0.Add(time.Second)))
	must.Eq(t, 0, federationLogLines(logs, "[WARN]"))
}

// TestFederation_LeaderStartResetsHealth checks that a server that starts the
// federation loops of a leader starts from a health that has seen nothing:
// what it saw while it led before is stale.
func TestFederation_LeaderStartResetsHealth(t *testing.T) {
	ci.Parallel(t)

	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu"}}
	enable := enableFederation(t, fed)
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.Region = "eu"
		c.federationLoopsOff = true
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)

	h := s.federation.health
	must.False(t, h.loss(hclog.NewNullLogger(), bus.FederationCapacityStream("us"), []string{"subject.a"}, time.Now()))
	stop := make(chan struct{})
	close(stop)
	s.federationLeader(stop)
	h.l.Lock()
	defer h.l.Unlock()
	must.MapEmpty(t, h.losses, must.Sprint("the health kept what an earlier leadership saw"))
}

// TestFederationHealth_Account checks the Warn of an account FEDERATION that
// stores more than its limit, which NATS lets the mirrors of a clustered
// region do: one Warn on the way above, naming bus.federation_max_bytes, one
// Info on the way back, nothing for a read that fails or an account without
// a limit.
func TestFederationHealth_Account(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	logger := federationHealthLogger(logs)
	h := newFederationHealth()
	read := func(store uint64, limit int64, err error) func() (*jetstream.AccountInfo, error) {
		return func() (*jetstream.AccountInfo, error) {
			if err != nil {
				return nil, err
			}
			info := &jetstream.AccountInfo{}
			info.Store, info.Limits.MaxStore = store, limit
			return info, nil
		}
	}
	warns := func() int { return federationLogLines(logs, "[WARN]", "federation: the account FEDERATION") }
	infos := func() int { return federationLogLines(logs, "[INFO]", "federation: the account FEDERATION") }

	h.account(logger, read(10, 100, nil))
	must.Eq(t, 0, warns())
	h.account(logger, read(150, 100, nil))
	must.Eq(t, 1, warns())
	must.Eq(t, 1, federationLogLines(logs, "[WARN]", "account_store=150", "account_max_store=100", "bus.federation_max_bytes"))
	h.account(logger, read(160, 100, nil))
	h.account(logger, read(0, 0, errors.New("no answer")))
	must.Eq(t, 1, warns())
	must.Eq(t, 0, infos())
	h.account(logger, read(90, 100, nil))
	must.Eq(t, 1, infos())
	h.account(logger, read(1000, 0, nil))
	h.account(logger, read(100, 100, nil))
	must.Eq(t, 1, warns())
	must.Eq(t, 1, infos())
}

// TestFederationMirrorLoss checks the loss check of a mirror: only a mirror
// caught up with its source (its last sequence at least the source's), and a
// source of at most federationLossCheckMax subjects, is checked; a subject of
// the source that the mirror lacks, or holds fewer times, is a loss, and a
// subject only the mirror holds is none.
func TestFederationMirrorLoss(t *testing.T) {
	ci.Parallel(t)

	const chunks = "$O.fed-packages.C.Hl2uBC1xKSvBN0yrsq2xvd"
	info := func(last uint64, subjects map[string]uint64) *jetstream.StreamInfo {
		return &jetstream.StreamInfo{State: jetstream.StreamState{
			LastSeq: last, NumSubjects: uint64(len(subjects)), Subjects: subjects,
		}}
	}
	kv := map[string]uint64{
		"$KV.fed-config.current":        1,
		"$KV.fed-config.history.1.1":    1,
		"$KV.fed-config.history.1.2":    1,
		"$O.fed-packages.M.b2JqZWN0LTE": 1,
		chunks:                          3,
	}
	without := func(subject string) map[string]uint64 {
		out := map[string]uint64{}
		for k, v := range kv {
			if k != subject {
				out[k] = v
			}
		}
		return out
	}
	with := func(subject string, n uint64) map[string]uint64 {
		out := without(subject)
		out[subject] = n
		return out
	}
	many := map[string]uint64{}
	for i := range federationLossCheckMax + 1 {
		many["$KV.fed-config.history.1."+strconv.Itoa(i)] = 1
	}
	must.MapLen(t, federationLossCheckMax+1, many)

	for _, tt := range []struct {
		name        string
		src, mirror *jetstream.StreamInfo
		missing     []string
		checked     bool
	}{
		{"equal subjects", info(9, kv), info(9, kv), nil, true},
		{"the mirror lacks a history key", info(9, kv), info(9, without("$KV.fed-config.history.1.2")), []string{"$KV.fed-config.history.1.2"}, true},
		{"the mirror holds two of three chunks of an object", info(9, kv), info(9, with(chunks, 2)), []string{chunks}, true},
		{"the mirror holds an extra subject", info(9, kv), info(9, with("$KV.fed-config.history.1.3", 1)), nil, true},
		{"the mirror holds more of a subject", info(9, kv), info(9, with(chunks, 4)), nil, true},
		{"the mirror is ahead", info(9, kv), info(12, kv), nil, true},
		{"the mirror lags", info(9, kv), info(8, without("$KV.fed-config.history.1.2")), nil, false},
		{"the source holds too many subjects", info(9, many), info(9, nil), nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			missing, checked := federationMirrorLoss(tt.src, tt.mirror)
			must.Eq(t, tt.checked, checked)
			must.Eq(t, tt.missing, missing)
		})
	}
}

// TestFederationLossKept checks that a missing subject is a loss only when
// the prune of the mirror's region keeps it: a history key or an object
// beyond the newest federationKeepVersions is none, unless current names the
// object or it is pinned; current, a key whose value on the mirror is no
// history entry, and a name that does not parse always are. Chunks are a
// loss only for a kept object whose meta the mirror holds. The mirrors of
// the other streams are not pruned: every missing subject is a loss.
func TestFederationLossKept(t *testing.T) {
	ci.Parallel(t)

	const versions = federationKeepVersions + 1
	d := pruneDigest("a")
	object := func(v uint64) string { return structs.FederationObjectName(1, v, d) }
	history := func(v uint64) string { return federationKeyPrefix + structs.FederationHistoryKey(1, v) }
	nuid := func(v uint64) string { return fmt.Sprintf("NUID%d", v) }
	current := federationKeyPrefix + structs.FederationCurrentKey
	bogus := federationKeyPrefix + "history.not-a-pair"
	invalid := history(99)
	badMeta := federationMetaPrefix + "!!!"

	config := map[string]uint64{current: 1, bogus: 1, invalid: 1}
	packages := map[string]uint64{badMeta: 1}
	nuids := map[string]string{}
	for v := uint64(1); v <= versions; v++ {
		config[history(v)] = 1
		packages[federationMetaSubject(object(v))] = 1
		packages[federationChunkSubject(nuid(v))] = 2
		if v > 1 {
			// The mirror's region pruned the oldest object: its meta is gone.
			nuids[object(v)] = nuid(v)
		}
	}
	configView := federationKeepView{invalid: map[string]bool{structs.FederationHistoryKey(1, 99): true}}
	packagesView := federationKeepView{keep: []string{object(versions)}, nuids: nuids}
	pinned := federationKeepView{keep: []string{object(versions), object(1)}, nuids: nuids}

	for _, tt := range []struct {
		name    string
		stream  string
		src     map[string]uint64
		view    federationKeepView
		missing []string
		kept    []string
	}{
		{"a history key the prune removes", bus.FederationConfigStream, config, configView,
			[]string{history(1)}, nil},
		{"a history key the prune keeps", bus.FederationConfigStream, config, configView,
			[]string{history(2)}, []string{history(2)}},
		{"current", bus.FederationConfigStream, config, configView,
			[]string{current}, []string{current}},
		{"a key that does not parse and one that is no history entry", bus.FederationConfigStream, config, configView,
			[]string{bogus, invalid}, []string{bogus, invalid}},
		{"the meta and chunks of an object the prune removes", bus.FederationPackagesStream, packages, packagesView,
			[]string{federationMetaSubject(object(1)), federationChunkSubject(nuid(1))}, nil},
		{"the meta and chunks of an object the prune keeps", bus.FederationPackagesStream, packages, packagesView,
			[]string{federationMetaSubject(object(5)), federationChunkSubject(nuid(5))},
			[]string{federationMetaSubject(object(5)), federationChunkSubject(nuid(5))}},
		{"the meta of a pinned object", bus.FederationPackagesStream, packages, pinned,
			[]string{federationMetaSubject(object(1))}, []string{federationMetaSubject(object(1))}},
		{"a meta that does not decode", bus.FederationPackagesStream, packages, packagesView,
			[]string{badMeta}, []string{badMeta}},
		{"a capacity message", bus.FederationCapacityStream("eu"), map[string]uint64{"capacity.eu": 1}, federationKeepView{},
			[]string{"capacity.eu"}, []string{"capacity.eu"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			must.Eq(t, tt.kept, federationLossKept(tt.stream, tt.src, tt.missing, tt.view))
		})
	}
}

// TestFederation_DurableNoProgressWarnsOnce checks that a durable whose
// mirror takes nothing, here the durable of us on the capacity of eu while us
// does not exist (and on KV_fed-config, whose lineage key is pending), is
// logged once per stream at Warn after federationStallPasses passes without
// progress, and never deleted.
func TestFederation_DurableNoProgressWarnsOnce(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	fed := &config.FederationConfig{Origin: "eu", Regions: []string{"eu", "us"}}
	enable := enableFederation(t, fed)
	s, cleanup := TestServer(t, func(c *Config) {
		enable(c)
		c.Region = "eu"
		c.federationLoopsOff = true
		c.Logger = hclog.NewInterceptLogger(&hclog.LoggerOptions{Name: "server", Level: hclog.Debug, Output: logs})
	})
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	js := federationJS(t, s)
	ctx := t.Context()

	waitBus(t, func() (bool, error) {
		err := s.reconcileFederation(ctx, js, fed)
		return err == nil, err
	})
	_, err := js.Publish(ctx, bus.FederationCapacitySubject("eu"), []byte("capacity of eu"))
	must.NoError(t, err)

	durable := bus.FederationMirrorConsumer("eu", "us")
	capacity := bus.FederationCapacityStream("eu")
	for range 6 {
		must.NoError(t, s.reconcileFederation(ctx, js, fed))
	}
	// The durable of us on KV_fed-config warns too: the lineage key the
	// config was made with is pending there.
	must.Eq(t, 2, federationLogLines(logs, "[WARN]", durable),
		must.Sprintf("Warns naming %s:\n%s", durable, logs.String()))
	must.Eq(t, 1, federationLogLines(logs, "[WARN]", durable, "stream="+capacity))
	must.Eq(t, 1, federationLogLines(logs, "[WARN]", durable, "stream="+bus.FederationConfigStream))
	info, err := federationDurableInfo(ctx, js, capacity, durable)
	must.NoError(t, err)
	must.Eq(t, uint64(1), info.NumPending)

	for range 3 {
		must.NoError(t, s.reconcileFederation(ctx, js, fed))
	}
	must.Eq(t, 2, federationLogLines(logs, "[WARN]", durable),
		must.Sprintf("Warns naming %s:\n%s", durable, logs.String()))
	_, err = federationDurableInfo(ctx, js, capacity, durable)
	must.NoError(t, err)
}
