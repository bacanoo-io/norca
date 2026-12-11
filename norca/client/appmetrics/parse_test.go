// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package appmetrics

import (
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/shoenig/test/must"
)

func set(names ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(names))
	for _, n := range names {
		m[n] = struct{}{}
	}
	return m
}

const promSeed = "# TYPE http_requests_in_flight gauge\n" +
	"http_requests_in_flight{path=\"/a\"} 30\n" +
	"http_requests_in_flight{path=\"/b\"} 12 1700000000000\n" +
	"# TYPE http_requests counter\nhttp_requests_total 1000\n" +
	"# TYPE latency histogram\nlatency_bucket{le=\"1\"} 3\nlatency_sum 2\nlatency_count 3\n" +
	"other_metric 5\ncheckout_queue 180\nbroken_name{ 4\nnan_value NaN\n"

func TestParsePrometheus(t *testing.T) {
	got, err := ParsePrometheus(strings.NewReader(promSeed),
		set("http_requests_in_flight", "http_requests_total", "latency_bucket", "latency_sum",
			"latency_count", "checkout_queue", "nan_value"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{
		"http_requests_in_flight": {Value: 42}, // label series summed
		"http_requests_total":     {Value: 1000, Counter: true},
		"checkout_queue":          {Value: 180}, // untyped is a gauge
	}, got) // histogram parts, NaN and other names absent
}

func TestParsePrometheus_MalformedIncludedLine(t *testing.T) {
	body := "checkout_queue{x=\"1\" 5\nqueue_b 7\nqueue_c abc\nqueue_d\n"
	got, err := ParsePrometheus(strings.NewReader(body),
		set("checkout_queue", "queue_b", "queue_c", "queue_d"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{"queue_b": {Value: 7}}, got)
}

func TestParsePrometheus_QuotedBraceInLabel(t *testing.T) {
	body := "q{a=\"}\\\"x\"} 4\n"
	got, err := ParsePrometheus(strings.NewReader(body), set("q"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{"q": {Value: 4}}, got)
}

func TestParsePrometheus_InfAndOverflowDropped(t *testing.T) {
	body := "a +Inf\nb -Inf\nc 1e308\nc 1e308\nd 3\n"
	got, err := ParsePrometheus(strings.NewReader(body), set("a", "b", "c", "d"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{"d": {Value: 3}}, got)
}

func TestParsePrometheus_LongLineSkipped(t *testing.T) {
	body := "q 1\nq{l=\"" + strings.Repeat("x", 3*maxLineLen) + "\"} 100\nr 2\n"
	got, err := ParsePrometheus(strings.NewReader(body), set("q", "r"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{"q": {Value: 1}, "r": {Value: 2}}, got)
}

func TestParsePrometheus_BodyBounded(t *testing.T) {
	body := "q 1\n" + strings.Repeat("# filler\n", maxBodyLen/8) + "r 2\n"
	_, err := ParsePrometheus(strings.NewReader(body), set("q", "r"))
	must.Error(t, err)
}

func TestParsePrometheus_HistogramAndSummaryParts(t *testing.T) {
	body := "# TYPE latency histogram\n" +
		"latency_bucket{le=\"1\"} 3\nlatency_bucket{le=\"+Inf\"} 5\nlatency_sum 2\nlatency_count 5\nlatency_created 17\n" +
		"rpc_seconds{quantile=\"0.5\"} 1\nrpc_seconds{quantile=\"0.9\"} 2\n" +
		"# TYPE sizes summary\nsizes_sum 9\nsizes_count 3\nsizes{quantile=\"0.5\"} 4\n" +
		"# TYPE depth gauge\ndepth 7\n# TYPE jobs counter\njobs_total 11\n"
	got, err := ParsePrometheus(strings.NewReader(body), set("latency_bucket", "latency_sum",
		"latency_count", "latency_created", "rpc_seconds", "sizes_sum", "sizes_count", "sizes", "depth", "jobs_total"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{
		"depth":      {Value: 7},
		"jobs_total": {Value: 11, Counter: true},
	}, got)
}

type failAfter struct {
	data string
	err  error
}

func (f *failAfter) Read(p []byte) (int, error) {
	if f.data == "" {
		return 0, f.err
	}
	n := copy(p, f.data)
	f.data = f.data[n:]
	return n, nil
}

func TestParsePrometheus_ReadErrorInLongLine(t *testing.T) {
	boom := errors.New("boom")
	r := &failAfter{data: "q 1\nq{l=\"" + strings.Repeat("x", 3*maxLineLen), err: boom}
	_, err := ParsePrometheus(r, set("q"))
	must.ErrorIs(t, err, boom)
}

func TestParsePrometheus_CRLFAndNoFinalNewline(t *testing.T) {
	got, err := ParsePrometheus(strings.NewReader("a 1\r\nb 2"), set("a", "b"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{"a": {Value: 1}, "b": {Value: 2}}, got)
}

func TestParseJSON(t *testing.T) {
	got, err := ParseJSON(strings.NewReader(`{"checkout_queue":180,"http_requests_in_flight":42,"s":"x","n":{}}`),
		set("checkout_queue", "http_requests_in_flight", "s"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{
		"checkout_queue":          {Value: 180},
		"http_requests_in_flight": {Value: 42},
	}, got)
}

func TestParseJSON_NotAnObject(t *testing.T) {
	_, err := ParseJSON(strings.NewReader("[1,2]"), set("a"))
	must.Error(t, err)
	_, err = ParseJSON(strings.NewReader(""), set("a"))
	must.Error(t, err)
}

func TestParseJSON_ValuesSkipped(t *testing.T) {
	got, err := ParseJSON(strings.NewReader(`{"a":1e999,"b":true,"c":null,"d":[1],"e":2.5}`),
		set("a", "b", "c", "d", "e"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{"e": {Value: 2.5}}, got)
}

func TestParseJSON_TooLarge(t *testing.T) {
	body := `{"a":1,"pad":"` + strings.Repeat("x", maxBodyLen) + `"}`
	_, err := ParseJSON(strings.NewReader(body), set("a"))
	must.Error(t, err)
}

func allFinite(m map[string]Reading) bool {
	for _, r := range m {
		if math.IsNaN(r.Value) || math.IsInf(r.Value, 0) {
			return false
		}
	}
	return true
}

func FuzzParsePrometheus(f *testing.F) {
	f.Add(promSeed)
	f.Add("a{b=\"c\"} 1\n# TYPE a counter\na_total 3\n")
	f.Add("a{")
	f.Add("a{x=\"\\")
	f.Fuzz(func(t *testing.T, body string) {
		got, err := ParsePrometheus(strings.NewReader(body),
			set("http_requests_in_flight", "http_requests_total", "latency", "checkout_queue", "a", "a_total"))
		must.NoError(t, err)
		must.True(t, allFinite(got))
	})
}

func FuzzParseJSON(f *testing.F) {
	f.Add(`{"checkout_queue":180,"http_requests_in_flight":42,"s":"x","n":{}}`)
	f.Add(`[1,2]`)
	f.Add(`{"a":`)
	f.Add(`{"a":1e999,"a":2}`)
	f.Fuzz(func(t *testing.T, body string) {
		got, err := ParseJSON(strings.NewReader(body), set("checkout_queue", "http_requests_in_flight", "a", "s"))
		if err == nil {
			must.True(t, allFinite(got))
		}
	})
}
