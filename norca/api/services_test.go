// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
	"github.com/shoenig/test/must"
)

func TestServiceRegistrations(t *testing.T) {
	testutil.Parallel(t)

	c, requests := recordingServer(t, `[{"ID":"s","ServiceName":"web/api"}]`)
	stubs, _, err := c.Services().List(&QueryOptions{Namespace: "prod"})
	must.NoError(t, err)
	must.Len(t, 1, stubs)
	for _, get := range []func() ([]*ServiceRegistration, *QueryMeta, error){
		func() ([]*ServiceRegistration, *QueryMeta, error) { return c.Services().Get("web/api", nil) },
		func() ([]*ServiceRegistration, *QueryMeta, error) { return c.Jobs().Services("a/b", nil) },
		func() ([]*ServiceRegistration, *QueryMeta, error) { return c.Allocations().Services("a", nil) },
	} {
		services, _, err := get()
		must.NoError(t, err)
		must.Len(t, 1, services)
		must.Eq(t, "s", services[0].ID)
	}
	_, err = c.Services().Delete("web/api", "s", nil)
	must.NoError(t, err)
	must.Eq(t, []string{
		"GET /v1/services?namespace=prod",
		"GET /v1/service/web%2Fapi",
		"GET /v1/job/a%2Fb/services",
		"GET /v1/allocation/a/services",
		"DELETE /v1/service/web%2Fapi/s",
	}, requests())
}

func TestService_Canonicalize(t *testing.T) {
	testutil.Parallel(t)

	j := &Job{Name: pointerOf("job")}
	tg := &TaskGroup{Name: pointerOf("group")}
	task := &Task{Name: "task"}
	s := &Service{
		TaggedAddresses: make(map[string]string),
	}

	s.Canonicalize(task, tg, j)

	must.Eq(t, fmt.Sprintf("%s-%s-%s", *j.Name, *tg.Name, task.Name), s.Name)
	must.Eq(t, "auto", s.AddressMode)
	must.Eq(t, OnUpdateRequireHealthy, s.OnUpdate)
	must.Eq(t, ServiceProviderNomad, s.Provider)
	must.Nil(t, s.Meta)
	must.Nil(t, s.CanaryMeta)
	must.Nil(t, s.TaggedAddresses)
}

func TestServiceDiscovery_Canonicalize(t *testing.T) {
	testutil.Parallel(t)

	j := &Job{Name: pointerOf("job")}
	tg := &TaskGroup{Name: pointerOf("group")}
	task := &Task{Name: "task"}

	// an unset overflow fraction stays unset: the servers fill in their
	// default at registration
	s := &Service{Provider: "nomad", Discovery: &ServiceDiscovery{}}
	s.Canonicalize(task, tg, j)
	must.Eq(t, "none", s.Discovery.Prefer)
	must.Nil(t, s.Discovery.OverflowFraction)

	// explicit values, including 0, are kept
	for _, f := range []float64{0, 0.2, 0.5} {
		s = &Service{Provider: "nomad", Discovery: &ServiceDiscovery{OverflowFraction: pointerOf(f)}}
		s.Canonicalize(task, tg, j)
		must.Eq(t, pointerOf(f), s.Discovery.OverflowFraction)
	}
}

// TestServiceDiscovery_UnmarshalJSON checks that a job sent as JSON with
// failover regions in a discovery block, or with an mtls upstream in a region
// or through a gateway, is refused when it is decoded, not stripped of them:
// service discovery and workload mTLS are region-local.
func TestServiceDiscovery_UnmarshalJSON(t *testing.T) {
	testutil.Parallel(t)

	const jobJSON = `{"Job": {"ID": "web", "TaskGroups": [{"Name": "web", "Services": [{
		"Name": "api", "Provider": "nomad",
		"Discovery": {"Prefer": "datacenter", "MinLocal": 2 %s},
		"MTLS": {"Mode": "sidecar", "Upstreams": [{"Name": "db", "Service": "postgres", "LocalPort": 5432 %s}]}
	}]}]}}`

	var ok JobRegisterRequest
	must.NoError(t, json.Unmarshal(fmt.Appendf(nil, jobJSON, "", ""), &ok))
	service := ok.Job.TaskGroups[0].Services[0]
	must.Eq(t, &ServiceDiscovery{Prefer: "datacenter", MinLocal: 2}, service.Discovery)
	must.Eq(t, []*ServiceMTLSUpstream{{Name: "db", Service: "postgres", LocalPort: 5432}}, service.MTLS.Upstreams)

	cases := []struct {
		name      string
		discovery string
		upstream  string
		want      error
	}{
		{name: "failover", discovery: `, "Failover": ["eu-1"]`, want: ErrDiscoveryFailover},
		{name: "failover lower case", discovery: `, "failover": []`, want: ErrDiscoveryFailover},
		{name: "upstream region", upstream: `, "Region": "eu-1"`, want: ErrMTLSUpstreamRegion},
		{name: "upstream gateway", upstream: `, "Gateway": "mtls-gateway"`, want: ErrMTLSUpstreamGateway},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var req JobRegisterRequest
			err := json.Unmarshal(fmt.Appendf(nil, jobJSON, tc.discovery, tc.upstream), &req)
			must.ErrorIs(t, err, tc.want)
		})
	}
}

func TestServiceCheck_Canonicalize(t *testing.T) {
	testutil.Parallel(t)

	j := &Job{Name: pointerOf("job")}
	tg := &TaskGroup{Name: pointerOf("group")}
	task := &Task{Name: "task"}
	s := &Service{
		Checks: []ServiceCheck{
			{
				Name: "check",
			},
		},
	}

	s.Canonicalize(task, tg, j)
	must.Eq(t, OnUpdateRequireHealthy, s.Checks[0].OnUpdate)
}

func TestService_Check_PassFail(t *testing.T) {
	testutil.Parallel(t)

	job := &Job{Name: pointerOf("job")}
	tg := &TaskGroup{Name: pointerOf("group")}
	task := &Task{Name: "task"}

	t.Run("enforce minimums", func(t *testing.T) {
		s := &Service{
			Checks: []ServiceCheck{{
				SuccessBeforePassing:   -1,
				FailuresBeforeCritical: -2,
			}},
		}

		s.Canonicalize(task, tg, job)
		must.Zero(t, s.Checks[0].SuccessBeforePassing)
		must.Zero(t, s.Checks[0].FailuresBeforeCritical)
	})

	t.Run("normal", func(t *testing.T) {
		s := &Service{
			Checks: []ServiceCheck{{
				SuccessBeforePassing:   3,
				FailuresBeforeCritical: 4,
			}},
		}

		s.Canonicalize(task, tg, job)
		must.Eq(t, 3, s.Checks[0].SuccessBeforePassing)
		must.Eq(t, 4, s.Checks[0].FailuresBeforeCritical)
	})
}

// TestService_CheckRestart asserts Service.CheckRestart settings are properly
// inherited by Checks.
func TestService_CheckRestart(t *testing.T) {
	testutil.Parallel(t)

	job := &Job{Name: pointerOf("job")}
	tg := &TaskGroup{Name: pointerOf("group")}
	task := &Task{Name: "task"}
	service := &Service{
		CheckRestart: &CheckRestart{
			Limit:          11,
			Grace:          pointerOf(11 * time.Second),
			IgnoreWarnings: true,
		},
		Checks: []ServiceCheck{
			{
				Name: "all-set",
				CheckRestart: &CheckRestart{
					Limit:          22,
					Grace:          pointerOf(22 * time.Second),
					IgnoreWarnings: true,
				},
			},
			{
				Name: "some-set",
				CheckRestart: &CheckRestart{
					Limit: 33,
					Grace: pointerOf(33 * time.Second),
				},
			},
			{
				Name: "unset",
			},
		},
	}

	service.Canonicalize(task, tg, job)
	must.Eq(t, 22, service.Checks[0].CheckRestart.Limit)
	must.Eq(t, 22*time.Second, *service.Checks[0].CheckRestart.Grace)
	must.True(t, service.Checks[0].CheckRestart.IgnoreWarnings)

	must.Eq(t, 33, service.Checks[1].CheckRestart.Limit)
	must.Eq(t, 33*time.Second, *service.Checks[1].CheckRestart.Grace)
	must.True(t, service.Checks[1].CheckRestart.IgnoreWarnings)

	must.Eq(t, 11, service.Checks[2].CheckRestart.Limit)
	must.Eq(t, 11*time.Second, *service.Checks[2].CheckRestart.Grace)
	must.True(t, service.Checks[2].CheckRestart.IgnoreWarnings)
}

func TestService_Connect_proxy_settings(t *testing.T) {
	testutil.Parallel(t)

	job := &Job{Name: pointerOf("job")}
	tg := &TaskGroup{Name: pointerOf("group")}
	task := &Task{Name: "task"}
	service := &Service{
		Connect: &ConsulConnect{
			SidecarService: &ConsulSidecarService{
				Proxy: &ConsulProxy{
					Upstreams: []*ConsulUpstream{
						{
							DestinationName:  "upstream",
							LocalBindPort:    80,
							Datacenter:       "dc2",
							LocalBindAddress: "127.0.0.2",
						},
					},
					LocalServicePort: 8000,
				},
			},
		},
	}

	service.Canonicalize(task, tg, job)
	proxy := service.Connect.SidecarService.Proxy
	must.Eq(t, "upstream", proxy.Upstreams[0].DestinationName)
	must.Eq(t, 80, proxy.Upstreams[0].LocalBindPort)
	must.Eq(t, "dc2", proxy.Upstreams[0].Datacenter)
	must.Eq(t, "127.0.0.2", proxy.Upstreams[0].LocalBindAddress)
	must.Eq(t, 8000, proxy.LocalServicePort)
}

func TestService_Tags(t *testing.T) {
	testutil.Parallel(t)

	// canonicalize does not modify eto or tags
	job := &Job{Name: pointerOf("job")}
	tg := &TaskGroup{Name: pointerOf("group")}
	task := &Task{Name: "task"}
	service := &Service{
		Tags:              []string{"a", "b"},
		CanaryTags:        []string{"c", "d"},
		EnableTagOverride: true,
	}

	service.Canonicalize(task, tg, job)
	must.True(t, service.EnableTagOverride)
	must.Eq(t, []string{"a", "b"}, service.Tags)
	must.Eq(t, []string{"c", "d"}, service.CanaryTags)
}
