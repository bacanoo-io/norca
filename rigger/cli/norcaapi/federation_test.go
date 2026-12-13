// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/rigger/resource"
)

func federationResource(kind resource.Kind, spec string) resource.Resource {
	return resource.Resource{Kind: kind, Name: "x", Spec: json.RawMessage(spec)}
}

// objectSpec returns the spec of an object of kind, as "group/Kind" or as a
// bare name in the group example.io.
func objectSpec(kind string) string {
	group := "example.io"
	if i := strings.LastIndex(kind, "/"); i >= 0 {
		group, kind = kind[:i], kind[i+1:]
	}

	return `{"group":"` + group + `","kind":"` + kind + `","name":"x"}`
}

// federationCase is a resource of a configuration package and the error of
// its check, by a word of it; none when wantErr is empty.
type federationCase struct {
	name    string
	fields  FederationFields
	r       resource.Resource
	wantErr string
}

// schedulerCases are the cases of a scheduler configuration: one that names
// an emergency switch is refused whatever the value, a null attribute names
// none.
func schedulerCases() []federationCase {
	return []federationCase{
		{
			"scheduler rejects job registration",
			FederationFields{},
			federationResource(resource.KindSchedulerConfig, `{"reject_job_registration":true}`), "reject_job_registration",
		},
		{
			"scheduler pauses the eval broker",
			FederationFields{},
			federationResource(resource.KindSchedulerConfig, `{"pause_eval_broker":true}`), "pause_eval_broker",
		},
		{
			"scheduler names job registration as not rejected",
			FederationFields{},
			federationResource(resource.KindSchedulerConfig, `{"reject_job_registration":false,"scheduler_algorithm":"spread"}`), "reject_job_registration",
		},
		{
			"scheduler names the eval broker as not paused",
			FederationFields{},
			federationResource(resource.KindSchedulerConfig, `{"pause_eval_broker":false}`), "pause_eval_broker",
		},
		{
			"scheduler with the switches null",
			FederationFields{},
			federationResource(resource.KindSchedulerConfig, `{"reject_job_registration":null,"pause_eval_broker":null,"scheduler_algorithm":"spread"}`), "",
		},
		{
			"scheduler with another field",
			FederationFields{},
			federationResource(resource.KindSchedulerConfig, `{"scheduler_algorithm":"spread"}`), "",
		},
	}
}

func TestFederationFields_CheckFederationFields(t *testing.T) {
	t.Parallel()

	tests := append(schedulerCases(), []federationCase{
		{
			"auth method with a client secret",
			FederationFields{},
			federationResource(resource.KindACLAuthMethod, `{"name":"sso","config":{"oidc_client_secret":"s3cret"}}`), "oidc_client_secret",
		},
		{
			"auth method without a client secret",
			FederationFields{},
			federationResource(resource.KindACLAuthMethod, `{"name":"sso","config":{"oidc_client_id":"norca"}}`), "",
		},
		{
			"DNSRecord is refused without allowed kinds",
			FederationFields{},
			federationResource(resource.KindObject, objectSpec("DNSRecord")), "DNSRecord",
		},
		{
			"DNSRecord is allowed by allowed kinds",
			FederationFields{AllowedKinds: []string{"DNSRecord"}},
			federationResource(resource.KindObject, objectSpec("DNSRecord")), "",
		},
		{
			"an other kind is not allowed by an other allowed kind",
			FederationFields{AllowedKinds: []string{"Other"}},
			federationResource(resource.KindObject, objectSpec("DNSRecord")), "DNSRecord",
		},
		{
			"a built-in name in another group is refused without allowed kinds",
			FederationFields{},
			federationResource(resource.KindObject, objectSpec("example.io/Tenant")), "example.io/Tenant",
		},
		{
			"a built-in name in another group is allowed by allowed kinds",
			FederationFields{AllowedKinds: []string{"Tenant"}},
			federationResource(resource.KindObject, objectSpec("example.io/Tenant")), "",
		},
		{
			"the Registry name of another group is refused without allowed kinds",
			FederationFields{},
			federationResource(resource.KindObject, objectSpec("harbor.example.com/Registry")), "harbor.example.com/Registry",
		},
		{
			"a record name is refused in another group even when allowed",
			FederationFields{AllowedKinds: []string{"Operation"}},
			federationResource(resource.KindObject, objectSpec("example.io/Operation")), "Operation",
		},
		{
			"a job is not checked here",
			FederationFields{},
			federationResource(resource.KindJob, `{"ID":"web"}`), "",
		},
		{
			"a namespace is not checked here",
			FederationFields{},
			federationResource(resource.KindNamespace, `{"name":"prod"}`), "",
		},
	}...)

	configuration, records := FederationObjectKinds()
	for _, k := range configuration {
		tests = append(tests, federationCase{"configuration object " + k, FederationFields{}, federationResource(resource.KindObject, objectSpec(k)), ""})
	}

	for _, k := range records {
		name := k[strings.LastIndex(k, "/")+1:]
		tests = append(tests, federationCase{"record object " + k, FederationFields{AllowedKinds: []string{name}}, federationResource(resource.KindObject, objectSpec(k)), name})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := tt.fields.CheckFederationFields(tt.r)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("CheckFederationFields() = %v, want nil", err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("CheckFederationFields() = %v, want an error naming %q", err, tt.wantErr)
			}
		})
	}
}

func TestFederationObjectKinds(t *testing.T) {
	t.Parallel()

	configuration, records := FederationObjectKinds()

	if want := []string{
		"norca.io/Tenant", "norca.io/CertificateIssuer", "norca.io/Certificate",
		"norca.io/NodeProvider", "norca.io/NodeGroup", "rigger.norca.io/Registry",
	}; !slices.Equal(configuration, want) {
		t.Errorf("configuration = %v, want %v", configuration, want)
	}

	if want := []string{
		"rigger.norca.io/Release", "rigger.norca.io/ReleaseRevision", "rigger.norca.io/Operation",
		"norca.io/CertificateOrder", "norca.io/VolumeSnapshotSchedule", "norca.io/CSIVolumeRequest",
	}; !slices.Equal(records, want) {
		t.Errorf("records = %v, want %v", records, want)
	}

	const marker = "changed"

	configuration[0], records[0] = marker, marker

	again, againRecords := FederationObjectKinds()
	if again[0] == marker || againRecords[0] == marker {
		t.Error("FederationObjectKinds returns the slices it keeps, want copies")
	}
}
