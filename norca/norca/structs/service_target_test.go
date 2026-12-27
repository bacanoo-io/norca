// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// The path of an HTTP check can't choose another target than the service.
func TestService_Validate_CheckPath(t *testing.T) {
	ci.Parallel(t)
	validate := func(provider, path string) error {
		return (&Service{Name: "web", PortLabel: "http", Provider: provider, Checks: []*ServiceCheck{{
			Name: "alive", Type: ServiceCheckHTTP, Path: path, Interval: 10 * time.Second, Timeout: time.Second,
		}}}).Validate()
	}
	for _, provider := range []string{ServiceProviderNomad, ServiceProviderConsul} {
		for _, path := range []string{"/", "health", "/health?full=1&next=http://x/", "/v1//x", "${NORCA_META_path}"} {
			must.NoError(t, validate(provider, path), must.Sprint(path))
		}
		for _, path := range []string{"http://example.com/", "//example.com/", "//10.0.0.1:80/x", "//user@/", "mailto:x"} {
			must.ErrorContains(t, validate(provider, path), "names a scheme or a host", must.Sprint(path))
		}
		must.ErrorContains(t, validate(provider, "//${attr.x}/"), "is not valid")
	}
}

// A group refuses a literal address of a service that belongs to the host.
func TestTaskGroup_Validate_ServiceAddress(t *testing.T) {
	ci.Parallel(t)
	const linkLocal, ofHost = "is link-local", "is that of the host itself"
	validate := func(networkMode, provider, address string, inTask bool) error {
		service := &Service{Name: "web", Provider: provider, Address: address}
		task := &Task{Name: "web", Driver: "docker"}
		tg := &TaskGroup{Name: "g", Tasks: []*Task{task}}
		if networkMode != "" {
			tg.Networks = Networks{{Mode: networkMode}}
		}
		if inTask {
			task.Services = []*Service{service}
		} else {
			tg.Services = []*Service{service}
		}
		return tg.validateServices()
	}

	for _, provider := range []string{ServiceProviderNomad, ServiceProviderConsul} {
		for _, inTask := range []bool{false, true} {
			for _, mode := range []string{"", "host", "bridge", "cni/calico"} {
				for _, address := range []string{"", "10.0.0.1", "2001:db8::1", "example.com", "localhost", "${attr.unique.network.ip-address}"} {
					must.NoError(t, validate(mode, provider, address, inTask), must.Sprint(mode, address))
				}
				for _, address := range []string{"169.254.169.254", "fe80::1", "fe80::1%eth0", "::ffff:169.254.169.254"} {
					must.ErrorContains(t, validate(mode, provider, address, inTask), linkLocal, must.Sprint(mode, address))
				}
			}
			for _, address := range []string{"127.0.0.1", "127.1.2.3", "::1", "::ffff:127.0.0.1"} {
				must.NoError(t, validate("", provider, address, inTask))
				must.NoError(t, validate("host", provider, address, inTask))
				must.ErrorContains(t, validate("bridge", provider, address, inTask), ofHost)
			}
		}
	}
}

// Two services whose names and ports give the same ID when they are joined are
// refused.
func TestTaskGroup_Validate_ServiceIDs(t *testing.T) {
	ci.Parallel(t)
	service := func(name, port string) *Service {
		return &Service{Name: name, PortLabel: port, Provider: ServiceProviderNomad}
	}
	validate := func(inGroup, inWeb, inWebAPI []*Service) error {
		tg := &TaskGroup{
			Name:     "g",
			Services: inGroup,
			Tasks:    []*Task{{Name: "web", Services: inWeb}, {Name: "web-api", Services: inWebAPI}},
		}
		return tg.validateServices()
	}
	one, two := service("api", "http-admin"), service("api-http", "admin")

	must.ErrorContains(t, validate(nil, []*Service{one, two}, nil),
		`"api" with the port "http-admin" and "api-http" with the port "admin" have the same ID`)
	must.ErrorContains(t, validate([]*Service{one, two}, nil, nil), "have the same ID")
	must.ErrorContains(t, validate(nil, []*Service{service("api-x", "p")}, []*Service{service("x", "p")}), "have the same ID")

	must.NoError(t, validate(nil, []*Service{one}, []*Service{two}))
	must.NoError(t, validate([]*Service{one}, []*Service{two}, nil))
	must.NoError(t, validate(nil, []*Service{service("api", "http"), service("api", "admin")}, nil))

	err := validate(nil, []*Service{one, one}, nil)
	must.ErrorContains(t, err, "Services are not unique")
	must.StrNotContains(t, err.Error(), "have the same ID")
}
