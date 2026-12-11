// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package controller_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/controller"
	"github.com/bacanoo-io/norca/norca/controller/envtest"
	"github.com/bacanoo-io/norca/norca/controller/fake"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

func newReportController(t *testing.T, b controller.Backend) *controller.Controller {
	t.Helper()
	r := controller.ReconcilerFunc(func(context.Context, controller.ObjectKey) (time.Duration, error) {
		return 0, nil
	})
	c, err := controller.New(b, r, controller.Options{Name: "widgets", Kind: widgetKind, Logger: testLogger(t)})
	must.NoError(t, err)
	return c
}

func TestController_ReportMetrics_Fake(t *testing.T) {
	b := fake.New()
	c := newReportController(t, b)

	values := map[string]float64{"queue_depth": 1240, "consumer_lag_seconds": 14.2}
	target := controller.MetricsTarget{Namespace: "prod", Job: "orders", Group: "worker"}
	must.NoError(t, c.ReportMetrics(context.Background(), target, values, controller.WithTTL(30*time.Second)))
	must.NoError(t, c.ReportMetrics(context.Background(), target, map[string]float64{"queue_depth": 1}))

	// The values are copied: a later change by the caller changes no record.
	values["queue_depth"] = 0

	reports := b.Reports()
	must.Len(t, 2, reports)
	must.Eq(t, &api.MetricsReport{
		Namespace: "prod",
		Target:    api.MetricsTarget{Job: "orders", Group: "worker"},
		Values:    map[string]float64{"queue_depth": 1240, "consumer_lag_seconds": 14.2},
		TTL:       30 * time.Second,
	}, reports[0])
	must.Eq(t, time.Duration(0), reports[1].TTL)
	must.Eq(t, 1, reports[1].Values["queue_depth"])
	must.Eq(t, 2, b.Calls("ReportMetrics"))

	// A failure is returned and records nothing.
	b.FailNext("ReportMetrics", controller.NewStatusError(http.StatusForbidden, "Permission denied"))
	err := c.ReportMetrics(context.Background(), target, values)
	must.Error(t, err)
	must.Len(t, 2, b.Reports())
}

// TestAPIBackend_ReportMetrics checks what the SDK sends and how it maps the
// answers of the servers.
func TestAPIBackend_ReportMetrics(t *testing.T) {
	status := http.StatusOK
	var got api.MetricsReport
	var namespace string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		must.Eq(t, http.MethodPut, r.Method)
		must.Eq(t, "/v1/metrics/report", r.URL.Path)
		namespace = r.URL.Query().Get("namespace")
		must.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		if status != http.StatusOK {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "refused", status)
			return
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	client, err := api.NewClient(&api.Config{Address: srv.URL})
	must.NoError(t, err)
	c := newReportController(t, controller.NewBackend(client))
	target := controller.MetricsTarget{Namespace: "prod", Job: "orders", Group: "worker"}
	values := map[string]float64{"queue_depth": 3}

	must.NoError(t, c.ReportMetrics(context.Background(), target, values, controller.WithTTL(time.Minute)))
	must.Eq(t, "prod", namespace)
	must.Eq(t, api.MetricsReport{
		Namespace: "prod",
		Target:    api.MetricsTarget{Job: "orders", Group: "worker"},
		Values:    values,
		TTL:       time.Minute,
	}, got)

	// A 429 is ErrThrottled, as for the writes of objects.
	status = http.StatusTooManyRequests
	err = c.ReportMetrics(context.Background(), target, values)
	must.ErrorIs(t, err, controller.ErrThrottled)
	must.True(t, controller.IsThrottled(err))

	// Any other refusal is returned as it is.
	status = http.StatusForbidden
	err = c.ReportMetrics(context.Background(), target, values)
	must.Error(t, err)
	must.False(t, controller.IsThrottled(err))
	var respErr api.UnexpectedResponseError
	must.True(t, errors.As(err, &respErr), must.Sprintf("got: %v", err))
	must.Eq(t, http.StatusForbidden, respErr.StatusCode())
}

// reportClient returns a client of the agent with the token of a policy.
func reportClient(t *testing.T, agent *envtest.Agent, name, rules string) *api.Client {
	t.Helper()
	_, err := agent.Client.ACLPolicies().Upsert(&api.ACLPolicy{Name: name, Rules: rules}, nil)
	must.NoError(t, err)
	token, _, err := agent.Client.ACLTokens().Create(&api.ACLToken{
		Name: name, Type: "client", Policies: []string{name},
	}, nil)
	must.NoError(t, err)
	conf := api.DefaultConfig()
	conf.Address = agent.Address
	conf.SecretID = token.SecretID
	client, err := api.NewClient(conf)
	must.NoError(t, err)
	return client
}

func TestEnvtest_ReportMetrics(t *testing.T) {
	agent := envtest.StartT(t, envtest.Options{ACL: true})

	task := api.NewTask("task", "raw_exec").SetConfig("command", "/bin/true")
	job := api.NewBatchJob("orders", "orders", "global", 50).
		AddDatacenter("dc1").
		AddTaskGroup(api.NewTaskGroup("worker", 1).AddTask(task))
	_, _, err := agent.Client.Jobs().Register(job, nil)
	must.NoError(t, err)

	target := controller.MetricsTarget{Namespace: "default", Job: "orders", Group: "worker"}
	values := map[string]float64{"queue_depth": 1240, "consumer_lag_seconds": 14.2}

	// A token that only submits metrics reports.
	submitter := newReportController(t, controller.NewBackend(reportClient(t, agent, "submitter",
		`namespace "default" { capabilities = ["submit-metrics"] }`)))
	// The bus of a new agent is ready a little after its leader.
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		return submitter.ReportMetrics(context.Background(), target, values, controller.WithTTL(time.Minute))
	}), wait.Timeout(30*time.Second), wait.Gap(200*time.Millisecond)))

	// The same target a moment later is throttled.
	err = submitter.ReportMetrics(context.Background(), target, values)
	must.ErrorIs(t, err, controller.ErrThrottled)

	// A token without the capability is refused.
	reader := newReportController(t, controller.NewBackend(reportClient(t, agent, "reader",
		`namespace "default" { capabilities = ["read-job"] }`)))
	err = reader.ReportMetrics(context.Background(), target, values)
	must.Error(t, err)
	must.False(t, controller.IsThrottled(err))
	var respErr api.UnexpectedResponseError
	must.True(t, errors.As(err, &respErr), must.Sprintf("got: %v", err))
	must.Eq(t, http.StatusForbidden, respErr.StatusCode())

	// A group the job does not have is not found.
	err = submitter.ReportMetrics(context.Background(),
		controller.MetricsTarget{Namespace: "default", Job: "orders", Group: "missing"}, values)
	must.True(t, errors.As(err, &respErr), must.Sprintf("got: %v", err))
	must.Eq(t, http.StatusNotFound, respErr.StatusCode())
}

func TestController_ReportMetrics_ObjectTarget(t *testing.T) {
	b := fake.New()
	c := newReportController(t, b)

	object := &controller.ObjectRef{Kind: controller.Kind{Group: "db.example.com", Kind: "PostgresCluster"}, Name: "billing"}
	must.Eq(t, "db.example.com/PostgresCluster/billing", object.String())
	must.NoError(t, c.ReportMetrics(context.Background(),
		controller.MetricsTarget{Namespace: "prod", Object: object},
		map[string]float64{"replication_lag_seconds": 15}))

	reports := b.Reports()
	must.Len(t, 1, reports)
	must.Eq(t, &api.MetricsReport{
		Namespace: "prod",
		Target:    api.MetricsTarget{Object: "db.example.com/PostgresCluster/billing"},
		Values:    map[string]float64{"replication_lag_seconds": 15},
	}, reports[0])

	// A target naming both an object and a task group is an error of the
	// caller: nothing is sent, rather than one of the two dropped.
	for _, target := range []controller.MetricsTarget{
		{Namespace: "prod", Object: object, Job: "orders"},
		{Namespace: "prod", Object: object, Group: "worker"},
		{Namespace: "prod", Object: object, Job: "orders", Group: "worker"},
	} {
		err := c.ReportMetrics(context.Background(), target, map[string]float64{"replication_lag_seconds": 15})
		must.ErrorContains(t, err, "both an object and a task group")
	}
	must.Len(t, 1, b.Reports())
	must.Eq(t, 1, b.Calls("ReportMetrics"))
}

// A throttled report says what it was for: the task group or the object.
func TestAPIBackend_ReportMetrics_ThrottleNamesTarget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer srv.Close()
	client, err := api.NewClient(&api.Config{Address: srv.URL})
	must.NoError(t, err)
	c := newReportController(t, controller.NewBackend(client))

	err = c.ReportMetrics(context.Background(), controller.MetricsTarget{Namespace: "prod", Job: "orders", Group: "worker"},
		map[string]float64{"queue_depth": 1})
	must.ErrorIs(t, err, controller.ErrThrottled)
	must.StrContains(t, err.Error(), "metrics prod/orders/worker:")

	object := &controller.ObjectRef{Kind: controller.Kind{Group: "db.example.com", Kind: "PostgresCluster"}, Name: "billing"}
	err = c.ReportMetrics(context.Background(), controller.MetricsTarget{Namespace: "prod", Object: object},
		map[string]float64{"replication_lag_seconds": 1})
	must.ErrorIs(t, err, controller.ErrThrottled)
	must.StrContains(t, err.Error(), "metrics prod/db.example.com/PostgresCluster/billing:")
}

func TestBacklogShare(t *testing.T) {
	weights := map[string]float64{"eu": 3, "us": 1}
	share, err := controller.BacklogShare(1000, weights, "eu")
	must.NoError(t, err)
	must.Eq(t, 750, share)
	share, err = controller.BacklogShare(1000, weights, "us")
	must.NoError(t, err)
	must.Eq(t, 250, share)

	nan, inf := math.NaN(), math.Inf(1)
	for name, tc := range map[string]struct {
		total   float64
		weights map[string]float64
		region  string
	}{
		"unknown region":        {1000, weights, "ap"},
		"zero weight, only":     {1000, map[string]float64{"eu": 0}, "eu"},
		"zero weight of region": {1000, map[string]float64{"eu": 0, "us": 1}, "eu"},
		"no weights":            {1000, nil, "eu"},
		"negative weight":       {1000, map[string]float64{"eu": 3, "us": -1}, "eu"},
		"nan weight":            {1000, map[string]float64{"eu": 3, "us": nan}, "eu"},
		"inf weight":            {1000, map[string]float64{"eu": inf, "us": 1}, "eu"},
		"nan total":             {nan, weights, "eu"},
		"inf total":             {inf, weights, "eu"},
		"negative total":        {-1, weights, "eu"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := controller.BacklogShare(tc.total, tc.weights, tc.region)
			must.Error(t, err)
			must.StrContains(t, err.Error(), tc.region)
		})
	}
}

func TestController_ReportMetricsShare_Fake(t *testing.T) {
	b := fake.New()
	c := newReportController(t, b)
	target := controller.MetricsTarget{Namespace: "prod", Job: "orders", Group: "worker"}

	must.NoError(t, c.ReportMetricsShare(context.Background(), target,
		map[string]float64{"queue_depth": 1000, "consumer_lag_seconds": 40},
		map[string]float64{"eu": 3, "us": 1}, "eu", controller.WithTTL(30*time.Second)))

	// One report, to the controller's own client, with every value scaled.
	must.Eq(t, 1, b.Calls("ReportMetrics"))
	reports := b.Reports()
	must.Len(t, 1, reports)
	must.Eq(t, &api.MetricsReport{
		Namespace: "prod",
		Target:    api.MetricsTarget{Job: "orders", Group: "worker"},
		Values:    map[string]float64{"queue_depth": 750, "consumer_lag_seconds": 30},
		TTL:       30 * time.Second,
	}, reports[0])

	// A region outside the share reports nothing.
	err := c.ReportMetricsShare(context.Background(), target, map[string]float64{"queue_depth": 1000},
		map[string]float64{"eu": 0, "us": 1}, "eu")
	must.Error(t, err)
	must.StrContains(t, err.Error(), "eu")
	must.Eq(t, 1, b.Calls("ReportMetrics"))

	// With no values the region and the weights are still checked, and
	// nothing is reported for a region outside the share.
	for _, values := range []map[string]float64{nil, {}} {
		err = c.ReportMetricsShare(context.Background(), target, values, map[string]float64{"eu": 3, "us": 1}, "ap")
		must.Error(t, err)
		must.StrContains(t, err.Error(), "ap")
		must.Eq(t, 1, b.Calls("ReportMetrics"))
	}

	// A failed report is returned.
	b.FailNext("ReportMetrics", controller.NewStatusError(http.StatusForbidden, "Permission denied"))
	err = c.ReportMetricsShare(context.Background(), target, map[string]float64{"queue_depth": 1000},
		map[string]float64{"eu": 3, "us": 1}, "eu")
	must.Error(t, err)
	must.Len(t, 1, b.Reports())
}
