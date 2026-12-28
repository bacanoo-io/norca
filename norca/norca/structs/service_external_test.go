// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func externalReg() *ServiceRegistration {
	return &ServiceRegistration{
		ID: "db", ServiceName: "db", Namespace: "default", Address: "10.0.0.5", Port: 5432,
		External: &ServiceExternal{
			Kind: ExternalServiceKindAddress,
			Checks: []*ExternalServiceCheck{
				{ID: "ttl", Name: "ttl", Type: ExternalCheckTypeTTL, TTL: 10 * time.Second},
			},
		},
	}
}

func TestServiceRegistration_ValidateExternal(t *testing.T) {
	ci.Parallel(t)

	must.NoError(t, externalReg().ValidateExternal())

	cases := map[string]func(*ServiceRegistration){
		"no id":           func(r *ServiceRegistration) { r.ID = "" },
		"bad name":        func(r *ServiceRegistration) { r.ServiceName = "a_b" },
		"no address":      func(r *ServiceRegistration) { r.Address = "" },
		"bad address":     func(r *ServiceRegistration) { r.Address = "not a host" },
		"bad port":        func(r *ServiceRegistration) { r.Port = 70000 },
		"alloc":           func(r *ServiceRegistration) { r.AllocID = "x" },
		"bad kind":        func(r *ServiceRegistration) { r.External.Kind = "cname" },
		"alias to ip":     func(r *ServiceRegistration) { r.External.Kind = ExternalServiceKindAlias },
		"short ttl":       func(r *ServiceRegistration) { r.External.Checks[0].TTL = time.Millisecond },
		"bad check type":  func(r *ServiceRegistration) { r.External.Checks[0].Type = "script" },
		"no check id":     func(r *ServiceRegistration) { r.External.Checks[0].ID = "" },
		"bad status":      func(r *ServiceRegistration) { r.External.Checks[0].InitialStatus = "ok" },
		"negative dca":    func(r *ServiceRegistration) { r.External.DeregisterCriticalAfter = -time.Second },
		"duplicate check": func(r *ServiceRegistration) { r.External.Checks = append(r.External.Checks, r.External.Checks[0]) },
		"bad http": func(r *ServiceRegistration) {
			r.External.Checks[0] = &ExternalServiceCheck{ID: "h", Type: ExternalCheckTypeHTTP, HTTP: "ftp://x", Interval: time.Second}
		},
		"bad tcp": func(r *ServiceRegistration) {
			r.External.Checks[0] = &ExternalServiceCheck{ID: "t", Type: ExternalCheckTypeTCP, TCP: "nohost", Interval: time.Second}
		},
		"tcp without a port": func(r *ServiceRegistration) {
			r.External.Checks[0] = &ExternalServiceCheck{ID: "t", Type: ExternalCheckTypeTCP, TCP: "10.0.0.5:", Interval: time.Second}
		},
		"tcp with neither host nor port": func(r *ServiceRegistration) {
			r.External.Checks[0] = &ExternalServiceCheck{ID: "t", Type: ExternalCheckTypeTCP, TCP: ":", Interval: time.Second}
		},
		"tcp port too high": func(r *ServiceRegistration) {
			r.External.Checks[0] = &ExternalServiceCheck{ID: "t", Type: ExternalCheckTypeTCP, TCP: "10.0.0.5:70000", Interval: time.Second}
		},
		"negative http timeout": func(r *ServiceRegistration) {
			r.External.Checks[0] = &ExternalServiceCheck{ID: "h", Type: ExternalCheckTypeHTTP, HTTP: "http://x", Interval: time.Second, Timeout: -time.Second}
		},
		"negative tcp timeout": func(r *ServiceRegistration) {
			r.External.Checks[0] = &ExternalServiceCheck{ID: "t", Type: ExternalCheckTypeTCP, TCP: "10.0.0.5:22", Interval: time.Second, Timeout: -time.Second}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			reg := externalReg()
			mutate(reg)
			must.Error(t, reg.ValidateExternal())
		})
	}

	// an alias points to a DNS name
	alias := externalReg()
	alias.External.Kind = ExternalServiceKindAlias
	alias.Address = "szamlazas.c9xk2.eu-central-1.rds.amazonaws.com"
	must.NoError(t, alias.ValidateExternal())

	// a tcp check may name its port
	named := externalReg()
	named.External.Checks[0] = &ExternalServiceCheck{ID: "t", Type: ExternalCheckTypeTCP, TCP: "db.example.com:http", Interval: time.Second, Timeout: time.Second}
	must.NoError(t, named.ValidateExternal())

	// http and tcp checks get their defaults
	check := &ExternalServiceCheck{ID: "h", Type: "HTTP", HTTP: "http://10.0.0.5/health", Timeout: time.Minute}
	check.Canonicalize()
	must.Eq(t, ExternalCheckTypeHTTP, check.Type)
	must.Eq(t, "GET", check.Method)
	must.Eq(t, DefaultExternalCheckInterval, check.Interval)
	must.Eq(t, DefaultExternalCheckInterval, check.Timeout)
}

func TestServiceRegistration_ExternalCopyEqualHealth(t *testing.T) {
	ci.Parallel(t)

	reg := externalReg()
	reg.External.Checks = append(reg.External.Checks, &ExternalServiceCheck{
		ID: "h", Type: ExternalCheckTypeHTTP, HTTP: "http://x/", Header: map[string][]string{"A": {"1"}}})
	cp := reg.Copy()
	must.True(t, reg.Equal(cp))
	cp.External.Checks[1].Header["A"][0] = "2"
	must.False(t, reg.Equal(cp))
	must.Eq(t, "1", reg.External.Checks[1].Header["A"][0])
	must.True(t, reg.External.HasTTLChecks())
	must.True(t, reg.External.HasNodeChecks())

	now := time.Unix(100, 0)
	reg.Checks = []*ServiceRegistrationCheck{
		{ID: "ttl", Status: ServiceHealthPassing},
		{ID: "h", Status: ServiceHealthWarning},
	}
	reg.SetExternalHealth(nil, now)
	must.True(t, reg.Ready)
	must.Eq(t, ServiceHealthWarning, reg.Health)
	must.Eq(t, now.UnixNano(), reg.HealthUpdatedAt)
	must.True(t, reg.Discoverable())

	next := reg.Copy()
	next.Checks[0].Status = ServiceHealthCritical
	next.SetExternalHealth(reg, now.Add(time.Minute))
	must.Eq(t, ServiceHealthCritical, next.Health)
	must.Eq(t, now.Add(time.Minute).UnixNano(), next.HealthUpdatedAt)
	must.False(t, next.Discoverable())

	// the same aggregate keeps the time of the last change
	same := next.Copy()
	same.Checks[1].Status = ServiceHealthPassing
	same.SetExternalHealth(next, now.Add(2*time.Minute))
	must.Eq(t, next.HealthUpdatedAt, same.HealthUpdatedAt)

	// stripping for old servers removes the external settings
	next.StripNorcaFields()
	must.Nil(t, next.External)
}

func TestServiceRegistration_Sanitize(t *testing.T) {
	ci.Parallel(t)

	// nothing to leave out: the registration itself
	plain := externalReg()
	must.True(t, plain == plain.Sanitize())
	nonExternal := &ServiceRegistration{ID: "web"}
	must.True(t, nonExternal == nonExternal.Sanitize())
	must.Nil(t, (*ServiceRegistration)(nil).Sanitize())

	reg := externalReg()
	reg.External.Checks = append(reg.External.Checks, &ExternalServiceCheck{
		ID: "h", Type: ExternalCheckTypeHTTP, HTTP: "https://user:pass@x.example:8443/health?token=abc#frag",
		Method: "POST", Header: map[string][]string{"Authorization": {"Bearer abc"}, "X-Api-Key": {"k1", "k2"}},
		Body: "secret=abc", TLSServerName: "x.example",
	})
	orig := reg.Copy()

	out := reg.Sanitize()
	must.True(t, reg.Equal(orig)) // not changed
	h := out.External.Checks[1]
	must.Eq(t, "https://<redacted>@x.example:8443/health?<redacted>#<redacted>", h.HTTP)
	must.Eq(t, map[string][]string{"Authorization": {"<redacted>"}, "X-Api-Key": {"<redacted>"}}, h.Header)
	must.Eq(t, "<redacted>", h.Body)
	must.Eq(t, "POST", h.Method)
	must.Eq(t, "x.example", h.TLSServerName)
	must.Eq(t, orig.External.Checks[0], out.External.Checks[0])

	// a URL that needs nothing left out stays; one that cannot be read goes
	for _, tc := range []struct{ in, want string }{
		{"http://x.example/health", "http://x.example/health"},
		{"https://token@x.example/", "https://<redacted>@x.example/"},
		{"x.example/health?token=abc", "<redacted>"},
		{"http://x.example/%zz?token=abc", "<redacted>"},
	} {
		reg := externalReg()
		reg.External.Checks[0] = &ExternalServiceCheck{ID: "h", Type: ExternalCheckTypeHTTP, HTTP: tc.in}
		must.Eq(t, tc.want, reg.Sanitize().External.Checks[0].HTTP, must.Sprint(tc.in))
	}
}
