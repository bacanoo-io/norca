// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// The checks of a service have different names, in a group as in a task. Checks
// without a name get the same default one.
func TestService_Validate_CheckNames(t *testing.T) {
	ci.Parallel(t)

	service := func(checks ...string) *Service {
		s := &Service{Name: "api", PortLabel: "http", Provider: ServiceProviderNomad}
		for _, name := range checks {
			s.Checks = append(s.Checks, &ServiceCheck{
				Name: name, Type: "http", Path: "/health", Interval: 10 * time.Second, Timeout: 2 * time.Second,
			})
		}
		return s
	}
	cases := []struct {
		name   string
		checks []string
		err    string
	}{
		{name: "one without a name", checks: []string{"", "ready"}},
		{name: "two names", checks: []string{"alive", "ready"}},
		{name: "one name twice", checks: []string{"alive", "alive"}, err: `check "alive" is duplicate`},
		{name: "two without a name", checks: []string{"", ""}, err: `check "service: \"api\" check" is duplicate`},
	}
	for _, tc := range cases {
		for level, add := range map[string]func(*TaskGroup, *Service){
			"group": func(tg *TaskGroup, s *Service) { tg.Services = []*Service{s} },
			"task":  func(tg *TaskGroup, s *Service) { tg.Tasks[0].Services = []*Service{s} },
		} {
			t.Run(tc.name+" in a "+level, func(t *testing.T) {
				job := MockJob()
				tg := job.TaskGroups[0]
				tg.Networks = Networks{{DynamicPorts: []Port{{Label: "http"}}}}
				tg.Services, tg.Tasks[0].Services = nil, nil
				tg.Tasks[0].Resources.Networks = nil
				add(tg, service(tc.checks...))
				job.Canonicalize()

				err := job.Validate()
				if tc.err == "" {
					must.NoError(t, err)
					return
				}
				must.ErrorContains(t, err, tc.err)
			})
		}
	}
}
