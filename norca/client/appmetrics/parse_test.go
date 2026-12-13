// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package appmetrics

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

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
		"nan_value":               {Unreadable: true},
	}, got) // histogram parts and other names absent
}

func TestParsePrometheus_MalformedIncludedLine(t *testing.T) {
	body := "checkout_queue{x=\"1\" 5\nqueue_b 7\nqueue_c abc\nqueue_d\n"
	got, err := ParsePrometheus(strings.NewReader(body),
		set("checkout_queue", "queue_b", "queue_c", "queue_d"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{
		"checkout_queue": {Unreadable: true},
		"queue_b":        {Value: 7},
		"queue_c":        {Unreadable: true},
		"queue_d":        {Unreadable: true},
	}, got)
}

func TestParsePrometheus_QuotedBraceInLabel(t *testing.T) {
	body := "q{a=\"}\\\"x\"} 4\n"
	got, err := ParsePrometheus(strings.NewReader(body), set("q"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{"q": {Value: 4}}, got)
}

func TestParsePrometheus_InfAndOverflowUnreadable(t *testing.T) {
	body := "a +Inf\nb -Inf\nc 1e308\nc 1e308\nd 3\n"
	got, err := ParsePrometheus(strings.NewReader(body), set("a", "b", "c", "d"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{
		"a": {Unreadable: true},
		"b": {Unreadable: true},
		"c": {Unreadable: true},
		"d": {Value: 3},
	}, got)
}

func TestParsePrometheus_LongLineUnreadable(t *testing.T) {
	body := "q 1\nq{l=\"" + strings.Repeat("x", 3*maxLineLen) + "\"} 100\nr 2\n"
	got, err := ParsePrometheus(strings.NewReader(body), set("q", "r"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{"q": {Unreadable: true}, "r": {Value: 2}}, got)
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
		"s":                       {Unreadable: true}, // included and not a number
	}, got)
}

func TestParseJSON_NotAnObject(t *testing.T) {
	_, err := ParseJSON(strings.NewReader("[1,2]"), set("a"))
	must.Error(t, err)
	_, err = ParseJSON(strings.NewReader(""), set("a"))
	must.Error(t, err)
}

// An included member that is not a finite number (null is what an encoder
// writes for NaN) is told as unreadable, not left out like a name the
// application does not have.
func TestParseJSON_ValuesUnreadable(t *testing.T) {
	got, err := ParseJSON(strings.NewReader(`{"a":1e999,"b":true,"c":null,"d":[1],"e":2.5,"x":null,"f":{"g":1}}`),
		set("a", "b", "c", "d", "e", "f", "absent"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{
		"a": {Unreadable: true},
		"b": {Unreadable: true},
		"c": {Unreadable: true},
		"d": {Unreadable: true},
		"e": {Value: 2.5},
		"f": {Unreadable: true},
	}, got)
}

// The last member of a repeated key decides, as for any JSON reader.
func TestParseJSON_RepeatedKey(t *testing.T) {
	got, err := ParseJSON(strings.NewReader(`{"a":1,"a":null,"b":null,"b":2}`), set("a", "b"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{"a": {Unreadable: true}, "b": {Value: 2}}, got)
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

func TestParsePrometheus_UnreadableSampleMarksName(t *testing.T) {
	tests := []struct {
		name string
		line string
	}{
		{name: "three fields", line: "q{a=\"2\"} 7 8 9"},
		{name: "timestamp is not a number", line: "q{a=\"2\"} 7 later"},
		{name: "nan value", line: "q{a=\"2\"} NaN"},
		{name: "infinite value", line: "q{a=\"2\"} +Inf"},
		{name: "no value", line: "q{a=\"2\"}"},
		{name: "label set not closed", line: "q{a=\"2\" 7"},
		{name: "exemplar without labels", line: "q{a=\"2\"} 7 # 0.5"},
		{name: "line over the limit", line: "q{a=\"" + strings.Repeat("x", 3*maxLineLen) + "\"} 7"},
		{name: "line over the limit after spaces", line: "  q{a=\"" + strings.Repeat("x", 3*maxLineLen) + "\"} 7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := "# TYPE q counter\nq{a=\"1\"} 5\n" + tt.line + "\nr 2\n"
			got, err := ParsePrometheus(strings.NewReader(body), set("q", "r"))
			must.NoError(t, err)
			// The sum of the series that could be read is not a value of q.
			must.Eq(t, map[string]Reading{"q": {Unreadable: true}, "r": {Value: 2}}, got)
		})
	}
}

func TestParsePrometheus_LongLineOfOtherName(t *testing.T) {
	long := strings.Repeat("x", 3*maxLineLen)
	body := "q 1\nother{l=\"" + long + "\"} 100\n# HELP q " + long + "\n" + long + " 3\n"
	got, err := ParsePrometheus(strings.NewReader(body), set("q"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{"q": {Value: 1}}, got)
}

func TestParsePrometheus_ExemplarAndFloatTimestamp(t *testing.T) {
	body := "# TYPE q counter\n" +
		"q{a=\"1\"} 5 # {trace_id=\"ab#c\"} 0.3 1700000000.123\n" +
		"q{a=\"2\"} 7 1700000000.5\n" +
		"q{a=\"3\"} 1 1700000000 # {trace_id=\"d\"} 1\n" +
		"q{a=\"#4\"} 2 # {} 1\n" +
		"# EOF\n"
	got, err := ParsePrometheus(strings.NewReader(body), set("q"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{"q": {Value: 15, Counter: true}}, got)
}

// A read in which one label series of a counter cannot be read must not look
// like a restart of the counter: the next full read would give the whole
// missing series as the increase of one interval.
func TestParsePrometheus_UnreadableSeriesGivesNoRateSpike(t *testing.T) {
	read := func(body string) map[string]Reading {
		got, err := ParsePrometheus(strings.NewReader("# TYPE q counter\n"+body), set("q"))
		must.NoError(t, err)
		return got
	}
	var r Rates
	must.MapEmpty(t, r.Values(t0, 0, read("q{a=\"1\"} 1000\nq{a=\"2\"} 10\n")))
	must.Eq(t, 0.2, r.Values(t0.Add(10*time.Second), 0, read("q{a=\"1\"} 1001\nq{a=\"2\"} 11\n"))["q"])
	must.MapEmpty(t, r.Values(t0.Add(20*time.Second), 0, read("q{a=\"1\"} 1002 # {t=\"x\"} bad\nq{a=\"2\"} 12\n")))
	must.Eq(t, 0.2, r.Values(t0.Add(30*time.Second), 0, read("q{a=\"1\"} 1003\nq{a=\"2\"} 13\n"))["q"])
}

// Without a TYPE line only the le and quantile labels tell a histogram or a
// summary: its sum and count are ever-growing values, not gauges.
func TestParsePrometheus_UntypedDistributionParts(t *testing.T) {
	include := set("latency_bucket", "latency_sum", "latency_count", "latency_created",
		"rpc_seconds", "rpc_seconds_sum", "rpc_seconds_count", "depth", "queue_count", "jobs_count")
	tests := []struct {
		name string
		body string
	}{
		{
			name: "parts after the series",
			body: "latency_bucket{le=\"1\"} 3\nlatency_bucket{le=\"+Inf\"} 5\nlatency_sum 2\nlatency_count 5\n" +
				"latency_created 17\n" +
				"rpc_seconds{quantile=\"0.5\"} 1\nrpc_seconds_sum 9\nrpc_seconds_count 3\n",
		},
		{
			name: "parts before the series",
			body: "latency_sum 2\nlatency_count 5\nlatency_created 17\nlatency_bucket{le=\"1\"} 3\n" +
				"rpc_seconds_sum 9\nrpc_seconds_count 3\nrpc_seconds{quantile=\"0.5\"} 1\n",
		},
		{
			name: "parts that cannot be read",
			body: "latency_sum NaN\nlatency_count 5 x y\nlatency_bucket{le=\"1\"} 3\n" +
				"rpc_seconds_sum\nrpc_seconds{quantile=\"0.5\"} NaN\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := tt.body + "depth 7\nqueue_count 4\n# TYPE jobs_count counter\njobs_count 11\n"
			got, err := ParsePrometheus(strings.NewReader(body), include)
			must.NoError(t, err)
			must.Eq(t, map[string]Reading{
				"depth":       {Value: 7},
				"queue_count": {Value: 4}, // no series of a distribution named queue
				"jobs_count":  {Value: 11, Counter: true},
			}, got)
		})
	}
}

// The series of the distribution need not be included to tell its parts.
func TestParsePrometheus_UntypedDistributionSeriesNotIncluded(t *testing.T) {
	body := "latency_bucket{le=\"1\"} 3\nlatency_sum 2\nrpc_seconds{quantile=\"0.5\"} 1\nrpc_seconds_count 3\n" +
		"other{le=\"" + strings.Repeat("x", 10) + "\"} 1\ndepth 7\n"
	got, err := ParsePrometheus(strings.NewReader(body), set("latency_sum", "rpc_seconds_count", "depth"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{"depth": {Value: 7}}, got)
}

// A declared type decides: the heuristic is for names with no TYPE line.
func TestParsePrometheus_TypedNameNextToDistribution(t *testing.T) {
	body := "# TYPE work_count gauge\nwork_count 4\nwork{quantile=\"0.5\"} 1\n"
	got, err := ParsePrometheus(strings.NewReader(body), set("work_count"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{"work_count": {Value: 4}}, got)
}

func TestParsePrometheus_BlankBeforeLabels(t *testing.T) {
	body := "# TYPE q counter\nq {a=\"1\"} 5\nq\t{a=\"2\"}\t7 1700000000000\nq  {} 1\n" +
		"lat_bucket {le=\"1\"} 3\nlat_sum 2\n"
	got, err := ParsePrometheus(strings.NewReader(body), set("q", "lat_sum"))
	must.NoError(t, err)
	must.Eq(t, map[string]Reading{"q": {Value: 13, Counter: true}}, got)
}
