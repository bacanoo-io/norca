// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"strconv"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/bus"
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

// TestFederationHealth_Loss checks the rate of the heal: one per mirror per
// federationHealInterval, each with one Warn. Inside the interval nothing is
// healed, and a loss is logged once: the first one after the heal, then each
// change of the missing count; a mirror found complete starts over.
func TestFederationHealth_Loss(t *testing.T) {
	ci.Parallel(t)

	logs := &syncBuffer{}
	logger := federationHealthLogger(logs)
	h := newFederationHealth()
	const stream = bus.FederationPackagesStream
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	warns := func() int { return federationLogLines(logs, "[WARN]", "stream="+stream) }
	heals := func() int { return federationLogLines(logs, "[WARN]", "stream="+stream, "rebuilding it") }

	must.True(t, h.loss(logger, stream, 1, t0))
	must.Eq(t, 1, warns())
	// The mirror made again lacks a message: no second heal, one Warn.
	must.False(t, h.loss(logger, stream, 1, t0.Add(time.Minute)))
	must.Eq(t, 2, warns())
	must.False(t, h.loss(logger, stream, 1, t0.Add(90*time.Second)))
	must.Eq(t, 2, warns())
	// Complete, then a new loss inside the interval: one Warn, no heal.
	must.False(t, h.loss(logger, stream, 0, t0.Add(2*time.Minute)))
	must.False(t, h.loss(logger, stream, 1, t0.Add(3*time.Minute)))
	must.Eq(t, 3, warns())
	must.False(t, h.loss(logger, stream, 1, t0.Add(4*time.Minute)))
	must.Eq(t, 3, warns())
	must.False(t, h.loss(logger, stream, 2, t0.Add(5*time.Minute)))
	must.Eq(t, 4, warns())
	must.Eq(t, 1, heals())
	// Past the interval the mismatch heals again.
	must.True(t, h.loss(logger, stream, 2, t0.Add(federationHealInterval+time.Second)))
	must.Eq(t, 5, warns())
	must.Eq(t, 2, heals())
	// Another mirror has its own interval.
	must.True(t, h.loss(logger, bus.FederationCapacityStream("eu"), 1, t0.Add(federationHealInterval+2*time.Second)))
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
		missing     int
		checked     bool
	}{
		{"equal subjects", info(9, kv), info(9, kv), 0, true},
		{"the mirror lacks a history key", info(9, kv), info(9, without("$KV.fed-config.history.1.2")), 1, true},
		{"the mirror holds two of three chunks of an object", info(9, kv), info(9, with(chunks, 2)), 1, true},
		{"the mirror holds an extra subject", info(9, kv), info(9, with("$KV.fed-config.history.1.3", 1)), 0, true},
		{"the mirror holds more of a subject", info(9, kv), info(9, with(chunks, 4)), 0, true},
		{"the mirror is ahead", info(9, kv), info(12, kv), 0, true},
		{"the mirror lags", info(9, kv), info(8, without("$KV.fed-config.history.1.2")), 0, false},
		{"the source holds too many subjects", info(9, many), info(9, nil), 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			missing, checked := federationMirrorLoss(tt.src, tt.mirror)
			must.Eq(t, tt.checked, checked)
			must.Eq(t, tt.missing, missing)
		})
	}
}

// TestFederation_DurableNoProgressWarnsOnce checks that a durable whose
// mirror takes nothing, here the durable of us on the capacity of eu while us
// does not exist, is logged once at Warn after federationStallPasses passes
// without progress, and never deleted.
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
	must.Eq(t, 1, federationLogLines(logs, "[WARN]", durable),
		must.Sprintf("Warns naming %s:\n%s", durable, logs.String()))
	must.Eq(t, 1, federationLogLines(logs, "[WARN]", durable, "stream="+capacity))
	info, err := federationDurableInfo(ctx, js, capacity, durable)
	must.NoError(t, err)
	must.Eq(t, uint64(1), info.NumPending)

	for range 3 {
		must.NoError(t, s.reconcileFederation(ctx, js, fed))
	}
	must.Eq(t, 1, federationLogLines(logs, "[WARN]", durable),
		must.Sprintf("Warns naming %s:\n%s", durable, logs.String()))
	_, err = federationDurableInfo(ctx, js, capacity, durable)
	must.NoError(t, err)
}
