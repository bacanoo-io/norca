// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/shoenig/test/must"
)

// forEachChange makes one change after the other in v, in its fields and in
// what they point to, and calls do after each with the path of the field. The
// change is taken back before the next one. The fields named in skip stay.
func forEachChange(t *testing.T, v reflect.Value, path string, skip []string, do func(path string)) {
	t.Helper()
	if slices.Contains(skip, path) {
		return
	}
	try := func(change reflect.Value) {
		old := reflect.New(v.Type()).Elem()
		old.Set(v)
		v.Set(change)
		do(path)
		v.Set(old)
	}
	switch v.Kind() {
	case reflect.Struct:
		if at, ok := v.Interface().(time.Time); ok {
			try(reflect.ValueOf(at.Add(time.Second)))
			return
		}
		for i := range v.NumField() {
			name := v.Type().Field(i).Name
			if path != "" {
				name = path + "." + name
			}
			forEachChange(t, v.Field(i), name, skip, do)
		}
	case reflect.Pointer:
		must.False(t, v.IsNil(), must.Sprintf("%s has no value in the test object", path))
		try(reflect.Zero(v.Type()))
		forEachChange(t, v.Elem(), path, skip, do)
	case reflect.Slice:
		must.Positive(t, v.Len(), must.Sprintf("%s has no value in the test object", path))
		try(reflect.Append(v.Slice3(0, v.Len(), v.Len()), v.Index(0)))
		forEachChange(t, reflect.Indirect(v.Index(0)), path+"[0]", skip, do)
	case reflect.Map:
		must.Positive(t, v.Len(), must.Sprintf("%s has no value in the test object", path))
		more := reflect.MakeMap(v.Type())
		for _, key := range v.MapKeys() {
			more.SetMapIndex(key, v.MapIndex(key))
		}
		more.SetMapIndex(reflect.ValueOf("another key"), v.MapIndex(v.MapKeys()[0]))
		try(more)
		if value := v.MapIndex(v.MapKeys()[0]); value.Kind() == reflect.Pointer {
			forEachChange(t, value.Elem(), path+"[]", skip, do)
		}
	case reflect.String:
		try(reflect.ValueOf(v.String() + "x").Convert(v.Type()))
	case reflect.Bool:
		try(reflect.ValueOf(!v.Bool()))
	case reflect.Int, reflect.Int64:
		try(reflect.ValueOf(v.Int() + 1).Convert(v.Type()))
	default:
		t.Fatalf("no change known for %s of kind %s", path, v.Kind())
	}
}

// hashedArtifact is an artifact whose hash is asked for as that of the other objects.
type hashedArtifact struct{ TaskArtifact }

func (a *hashedArtifact) SetHash() []byte { return []byte(a.Hash()) }

// The state store does not write an ACL object whose hash is the one it has. A
// field that is not in the hash could never be changed. A client does not
// download an artifact whose hash it has seen in the task.
func TestHashes_EveryField(t *testing.T) {
	ci.Parallel(t)

	stored := []string{"Hash", "CreateIndex", "ModifyIndex", "CreateTime", "ModifyTime"}
	cases := []struct {
		name string
		obj  interface{ SetHash() []byte }
		skip []string
	}{
		{
			name: "role",
			obj:  &ACLRole{ID: "id", Name: "ops", Description: "text", Policies: []*ACLRolePolicyLink{{Name: "read"}}},
			skip: stored,
		},
		{
			name: "token",
			obj: &ACLToken{
				AccessorID: "id", Name: "ops", Type: ACLClientToken, Policies: []string{"read"},
				Roles:          []*ACLTokenRoleLink{{ID: "role"}},
				ExpirationTime: pointer.Of(time.Unix(1000, 0)), ExpirationTTL: time.Hour,
			},
			// The secret of a token never changes and has no place in a hash
			// that lists show. The name of a role is not stored in a token.
			skip: append([]string{"SecretID", "Roles[0].Name"}, stored...),
		},
		{
			name: "policy",
			obj: &ACLPolicy{
				Name: "read", Description: "text", Rules: `node { policy = "read" }`,
				JobACL: &JobACL{Namespace: "default", JobID: "web", Group: "api", Task: "main"},
			},
			// generated from Rules
			skip: append([]string{"RulesJSON"}, stored...),
		},
		{
			name: "auth method",
			obj: &ACLAuthMethod{
				Name: "sso", Type: ACLAuthMethodTypeJWT, MaxTokenTTL: time.Hour, Default: true,
				Config: &ACLAuthMethodConfig{
					JWTValidationPubKeys: []string{"key"},
					JWKSURL:              "https://jwks.example.com",
					OIDCDiscoveryURL:     "https://sso.example.com",
					OIDCClientID:         "norca",
					OIDCClientSecret:     "secret",
					OIDCScopes:           []string{"groups"},
					BoundAudiences:       []string{"norca"},
					BoundIssuer:          []string{"https://issuer.example.com"},
					AllowedRedirectURIs:  []string{"https://norca.example.com/callback"},
					DiscoveryCaPem:       []string{"pem"},
					JWKSCACert:           "ca",
					SigningAlgs:          []string{"RS256"},
					ExpirationLeeway:     time.Second,
					NotBeforeLeeway:      time.Second,
					ClockSkewLeeway:      time.Second,
					ClaimMappings:        map[string]string{"a": "1"},
					ListClaimMappings:    map[string]string{"b": "2"},
				},
			},
			skip: stored,
		},
		{
			name: "binding rule",
			obj: &ACLBindingRule{
				ID: "id", Description: "text", AuthMethod: "sso", Selector: "a in list.groups",
				BindType: ACLBindingRuleBindTypeRole, BindName: "ops",
			},
			skip: stored,
		},
		{
			name: "namespace",
			obj: &Namespace{
				Name: "web", Description: "text", Quota: "small", Meta: map[string]string{"a": "1"},
				Capabilities:          &NamespaceCapabilities{EnabledTaskDrivers: []string{"docker"}, DisabledTaskDrivers: []string{"exec"}},
				NodePoolConfiguration: &NamespaceNodePoolConfiguration{Default: "all", Allowed: []string{"gpu"}, Denied: []string{"dev"}},
			},
			skip: stored,
		},
		{
			name: "node pool",
			obj: &NodePool{
				Name: "gpu", Description: "text", Meta: map[string]string{"a": "1"},
				SchedulerConfiguration: &NodePoolSchedulerConfiguration{
					SchedulerAlgorithm: SchedulerAlgorithmSpread, MemoryOversubscriptionEnabled: pointer.Of(true),
				},
			},
			skip: stored,
		},
		{
			name: "artifact",
			obj: &hashedArtifact{TaskArtifact{
				GetterSource: "https://files.example.com/a", GetterOptions: map[string]string{"depth": "1"},
				GetterHeaders: map[string]string{"X-Team": "ops"}, GetterMode: "file", RelativeDest: "local/a",
			}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := slices.Clone(tc.obj.SetHash())
			forEachChange(t, reflect.ValueOf(tc.obj).Elem(), "", tc.skip, func(path string) {
				if slices.Equal(before, tc.obj.SetHash()) {
					t.Errorf("a change of %s does not change the hash", path)
				}
			})
			must.Eq(t, before, tc.obj.SetHash())
		})
	}
}

// Two objects whose fields give the same text one after the other are not the
// same object.
func TestHashes_SeparateFields(t *testing.T) {
	ci.Parallel(t)

	links := func(names ...string) (out []*ACLRolePolicyLink) {
		for _, name := range names {
			out = append(out, &ACLRolePolicyLink{Name: name})
		}
		return out
	}
	type hashed interface{ SetHash() []byte }
	cases := []struct {
		name string
		a, b hashed
	}{
		{"role, policies", &ACLRole{Name: "ops", Policies: links("read", "write")}, &ACLRole{Name: "ops", Policies: links("readwrite")}},
		{"role, name and description", &ACLRole{Name: "op", Description: "s"}, &ACLRole{Name: "ops"}},
		{"role, description and policy", &ACLRole{Description: "read"}, &ACLRole{Policies: links("read")}},
		{"token, policies", &ACLToken{Policies: []string{"read", "write"}}, &ACLToken{Policies: []string{"readwrite"}}},
		{"token, policy and role", &ACLToken{Policies: []string{"ops"}}, &ACLToken{Roles: []*ACLTokenRoleLink{{ID: "ops"}}}},
		{"token, name and type", &ACLToken{Name: "ops", Type: "client"}, &ACLToken{Name: "opsclient"}},
		{"policy, name and description", &ACLPolicy{Name: "re", Description: "ad"}, &ACLPolicy{Name: "read"}},
		{"policy, rules and job", &ACLPolicy{Rules: "web"}, &ACLPolicy{JobACL: &JobACL{JobID: "web"}}},
		{"policy, group and task", &ACLPolicy{JobACL: &JobACL{Group: "web"}}, &ACLPolicy{JobACL: &JobACL{Task: "web"}}},
		{"auth method, name and type", &ACLAuthMethod{Name: "sso", Type: "JWT"}, &ACLAuthMethod{Name: "ssoJWT"}},
		{"binding rule, description and method", &ACLBindingRule{Description: "ops", AuthMethod: "so"}, &ACLBindingRule{Description: "op", AuthMethod: "sso"}},
		{"binding rule, selector and type", &ACLBindingRule{Selector: "a", BindType: "role"}, &ACLBindingRule{Selector: "arole"}},
		{"namespace, enabled and disabled driver", &Namespace{Capabilities: &NamespaceCapabilities{EnabledTaskDrivers: []string{"exec"}}}, &Namespace{Capabilities: &NamespaceCapabilities{DisabledTaskDrivers: []string{"exec"}}}},
		{"namespace, allowed and denied pool", &Namespace{NodePoolConfiguration: &NamespaceNodePoolConfiguration{Allowed: []string{"gpu"}}}, &Namespace{NodePoolConfiguration: &NamespaceNodePoolConfiguration{Denied: []string{"gpu"}}}},
		{"node pool, name and description", &NodePool{Name: "gp", Description: "u"}, &NodePool{Name: "gpu"}},
		{"node pool, key and value", &NodePool{Meta: map[string]string{"a": "bc"}}, &NodePool{Meta: map[string]string{"ab": "c"}}},
		{"artifact, option and header", &hashedArtifact{TaskArtifact{GetterOptions: map[string]string{"a": "b"}}}, &hashedArtifact{TaskArtifact{GetterHeaders: map[string]string{"a": "b"}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must.NotEq(t, tc.a.SetHash(), tc.b.SetHash())
		})
	}
}

func TestNetworkResource_Equal_EveryField(t *testing.T) {
	ci.Parallel(t)

	network := &NetworkResource{
		Mode: "bridge", Device: "eth0", CIDR: "10.0.0.0/8", IP: "10.0.0.1", Hostname: "web", MBits: 50,
		DNS:           &DNSConfig{Servers: []string{"10.0.0.2"}, Searches: []string{"example.com"}, Options: []string{"ndots:2"}},
		ReservedPorts: []Port{{Label: "http", Value: 80, To: 8080, HostNetwork: "public"}},
		DynamicPorts:  []Port{{Label: "admin", Value: 20000, To: 81, HostNetwork: "private"}},
	}
	other := network.Copy()
	must.True(t, network.Equal(other))
	forEachChange(t, reflect.ValueOf(network).Elem(), "", nil, func(path string) {
		if network.Equal(other) || other.Equal(network) {
			t.Errorf("a change of %s makes no other network", path)
		}
	})

	// 80 to 8080 is not 808 to 080.
	must.False(t, (&NetworkResource{ReservedPorts: []Port{{Label: "http", Value: 80, To: 8080}}}).Equal(
		&NetworkResource{ReservedPorts: []Port{{Label: "http", Value: 808, To: 80}}}))
	must.True(t, (&NetworkResource{ReservedPorts: []Port{}}).Equal(&NetworkResource{}))

	must.True(t, (*NetworkResource)(nil).Equal(nil))
	must.False(t, network.Equal(nil))
	must.False(t, (*NetworkResource)(nil).Equal(network))
}
