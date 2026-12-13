// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package appmetrics

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/stretchr/testify/require"
)

func scrapeAlloc(mode string, ports ...structs.AllocatedPortMapping) *structs.Allocation {
	return &structs.Allocation{
		TaskGroup: "web",
		Job: &structs.Job{TaskGroups: []*structs.TaskGroup{{
			Name:     "web",
			Networks: structs.Networks{{Mode: mode}},
		}}},
		AllocatedResources: &structs.AllocatedResources{
			Shared: structs.AllocatedSharedResources{Ports: ports},
		},
	}
}

func TestTargetFor(t *testing.T) {
	port := structs.AllocatedPortMapping{Label: "http", To: 8080, Value: 25000, HostIP: "10.0.0.4"}
	m := &structs.TaskGroupMetrics{Port: "http", Include: []string{"queue_depth"}}

	cases := []struct {
		name    string
		alloc   *structs.Allocation
		status  *structs.AllocNetworkStatus
		m       *structs.TaskGroupMetrics
		want    string
		wantErr bool
	}{
		{"bridge", scrapeAlloc("bridge", port), &structs.AllocNetworkStatus{Address: "172.26.64.5"}, m, "http://172.26.64.5:8080/metrics", false},
		{"cni", scrapeAlloc("cni/mynet", port), &structs.AllocNetworkStatus{Address: "172.26.64.5"}, m, "http://172.26.64.5:8080/metrics", false},
		{"host", scrapeAlloc("host", port), nil, m, "http://10.0.0.4:25000/metrics", false},
		{"custom path", scrapeAlloc("host", port), nil, &structs.TaskGroupMetrics{Port: "http", Path: "/stats"}, "http://10.0.0.4:25000/stats", false},
		{"unknown label", scrapeAlloc("host", port), nil, &structs.TaskGroupMetrics{Port: "nope"}, "", true},
		{"bridge without address", scrapeAlloc("bridge", port), &structs.AllocNetworkStatus{}, m, "", true},
		{"bridge without status", scrapeAlloc("bridge", port), nil, m, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := TargetFor(c.alloc, c.status, c.m)
			if c.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.want, got.URL)
		})
	}

	got, err := TargetFor(scrapeAlloc("host", port), nil, m)
	require.NoError(t, err)
	require.Equal(t, structs.AppMetricsFormatPrometheus, got.Format)
	require.Contains(t, got.Include, "queue_depth")
}

func TestScraper_Read(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
		timeout time.Duration
		want    map[string]float64
		errText string
		within  time.Duration
	}{
		{"ok", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("queue_depth 7\n"))
		}, 2 * time.Second, map[string]float64{"queue_depth": 7}, "", 0},
		{"too large", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(strings.Repeat("#", structs.AppMetricsMaxBody+1)))
		}, 2 * time.Second, nil, "larger than 65536 bytes", 0},
		{"redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/other", http.StatusFound)
		}, 2 * time.Second, nil, "302", 0},
		{"server error", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}, 2 * time.Second, nil, "500", 0},
		{"slow", func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(3 * time.Second)
		}, 2 * time.Second, nil, "", 2500 * time.Millisecond},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(c.handler)
			defer srv.Close()
			tgt := Target{
				URL:     srv.URL + "/metrics",
				Format:  structs.AppMetricsFormatPrometheus,
				Include: map[string]struct{}{"queue_depth": {}},
			}
			start := time.Now()
			got, err := NewScraper(c.timeout).Read(context.Background(), tgt)
			if c.want == nil {
				require.Error(t, err)
				require.Contains(t, err.Error(), c.errText)
				if c.within > 0 {
					require.Less(t, time.Since(start), c.within)
				}
				return
			}
			require.NoError(t, err)
			require.Len(t, got, len(c.want))
			for k, v := range c.want {
				require.Equal(t, v, got[k].Value)
			}
		})
	}
}

func TestScraper_ReadsJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"queue_depth": 3}`))
	}))
	defer srv.Close()
	got, err := NewScraper(time.Second).Read(context.Background(), Target{
		URL: srv.URL, Format: structs.AppMetricsFormatJSON,
		Include: map[string]struct{}{"queue_depth": {}},
	})
	require.NoError(t, err)
	require.Equal(t, 3.0, got["queue_depth"].Value)
}

func TestScraper_TransportHasNoProxy(t *testing.T) {
	tr, ok := NewScraper(time.Second).client.Transport.(*http.Transport)
	require.True(t, ok, "the scraper must use its own *http.Transport")
	require.Nil(t, tr.Proxy)
}

func TestScraper_TrickledBodyTimesOut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("queue_depth 7\n"))
		w.(http.Flusher).Flush()
		select {
		case <-time.After(3 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	start := time.Now()
	got, err := NewScraper(time.Second).Read(context.Background(), Target{
		URL: srv.URL, Format: structs.AppMetricsFormatPrometheus,
		Include: map[string]struct{}{"queue_depth": {}},
	})
	require.Error(t, err)
	require.Nil(t, got)
	require.Less(t, time.Since(start), 1500*time.Millisecond)
}

func TestNewScraper_NonPositiveTimeoutStillBounds(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		require.Greater(t, NewScraper(d).client.Timeout, time.Duration(0))
	}
}

func TestScraper_IgnoresProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("queue_depth 1\n"))
	}))
	defer srv.Close()
	got, err := NewScraper(time.Second).Read(context.Background(), Target{
		URL: srv.URL, Format: structs.AppMetricsFormatPrometheus,
		Include: map[string]struct{}{"queue_depth": {}},
	})
	require.NoError(t, err)
	require.Equal(t, 1.0, got["queue_depth"].Value)
}

func TestScraper_HugeHeaderFails(t *testing.T) {
	headerLen := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Padding", strings.Repeat("a", headerLen))
		_, _ = w.Write([]byte("queue_depth 1\n"))
	}))
	defer srv.Close()
	tgt := Target{
		URL: srv.URL, Format: structs.AppMetricsFormatPrometheus,
		Include: map[string]struct{}{"queue_depth": {}},
	}

	// The headers of an ordinary response fit.
	headerLen = 2 << 10
	got, err := NewScraper(time.Second).Read(context.Background(), tgt)
	require.NoError(t, err)
	require.Equal(t, 1.0, got["queue_depth"].Value)

	// A megabyte of headers is refused, like a body over the limit.
	headerLen = 1 << 20
	got, err = NewScraper(time.Second).Read(context.Background(), tgt)
	require.Error(t, err)
	require.Nil(t, got)

	tr, ok := NewScraper(time.Second).client.Transport.(*http.Transport)
	require.True(t, ok)
	require.Equal(t, int64(maxResponseHeaderLen), tr.MaxResponseHeaderBytes)
}
