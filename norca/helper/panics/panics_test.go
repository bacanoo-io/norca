// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package panics

import (
	"bytes"
	"errors"
	"testing"

	"github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

func TestPass(t *testing.T) {
	ci.Parallel(t)

	failed := errors.New("failed")
	var missing *struct{ name string }
	cases := []struct {
		name string
		pass func() error
		err  error
		log  []string
	}{
		{name: "it works", pass: func() error { return nil }},
		{name: "it fails", pass: func() error { return failed }, err: failed},
		{
			name: "it panics with a value",
			pass: func() error { panic("the password is hunter2") },
			err:  ErrPass,
			log:  []string{"loop=test", "panic of type string", "panics_test.go"},
		},
		{
			name: "it panics in the runtime",
			pass: func() error { return errors.New(missing.name) },
			err:  ErrPass,
			log:  []string{"loop=test", "nil pointer dereference", "panics_test.go"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var log bytes.Buffer
			err := Pass(hclog.New(&hclog.LoggerOptions{Output: &log}), "test", tc.pass)
			must.True(t, errors.Is(err, tc.err), must.Sprintf("error: %v", err))
			must.StrNotContains(t, log.String(), "hunter2")
			for _, part := range tc.log {
				must.StrContains(t, log.String(), part)
			}
			if tc.log == nil {
				must.Eq(t, "", log.String())
			}
		})
	}
}

// A panic is counted for its loop, a failed pass is not.
func TestPass_Metric(t *testing.T) {
	// not parallel: the sink is the one of the process
	sink := metrics.NewInmemSink(1e12, 1e12)
	_, err := metrics.NewGlobal(&metrics.Config{FilterDefault: true}, sink)
	must.NoError(t, err)
	t.Cleanup(func() { _, _ = metrics.NewGlobal(metrics.DefaultConfig(""), &metrics.BlackholeSink{}) })

	logger := hclog.NewNullLogger()
	_ = Pass(logger, "a", func() error { panic("x") })
	_ = Pass(logger, "a", func() error { panic("x") })
	_ = Pass(logger, "b", func() error { return errors.New("failed") })

	counted := map[string]int{}
	for _, interval := range sink.Data() {
		for name, sample := range interval.Counters {
			counted[name] += sample.Count
		}
	}
	must.Eq(t, map[string]int{"server.leader.pass_panics;loop=a": 2}, counted)
}
