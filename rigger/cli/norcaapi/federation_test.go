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

func objectSpec(kind string) string {
	return `{"group":"example.io","kind":"` + kind + `","name":"x"}`
}

func TestFederationFields_CheckFederationFields(t *testing.T) {
	t.Parallel()

	type federationCase struct {
		name    string
		fields  FederationFields
		r       resource.Resource
		wantErr string
	}

	tests := []federationCase{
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
			"scheduler with both switches off",
			FederationFields{},
			federationResource(resource.KindSchedulerConfig, `{"reject_job_registration":false,"pause_eval_broker":false}`), "",
		},
		{
			"scheduler with another field",
			FederationFields{},
			federationResource(resource.KindSchedulerConfig, `{"scheduler_algorithm":"spread"}`), "",
		},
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
			"a job is not checked here",
			FederationFields{},
			federationResource(resource.KindJob, `{"ID":"web"}`), "",
		},
		{
			"a namespace is not checked here",
			FederationFields{},
			federationResource(resource.KindNamespace, `{"name":"prod"}`), "",
		},
	}

	configuration, records := FederationObjectKinds()
	for _, k := range configuration {
		tests = append(tests, federationCase{"configuration object " + k, FederationFields{}, federationResource(resource.KindObject, objectSpec(k)), ""})
	}

	for _, k := range records {
		tests = append(tests, federationCase{"record object " + k, FederationFields{AllowedKinds: []string{k}}, federationResource(resource.KindObject, objectSpec(k)), k})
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

	if want := []string{"Tenant", "CertificateIssuer", "Certificate", "NodeProvider", "NodeGroup", "Registry", "VolumeSnapshotSchedule", "CSIVolumeRequest"}; !slices.Equal(configuration, want) {
		t.Errorf("configuration = %v, want %v", configuration, want)
	}

	if want := []string{"Release", "ReleaseRevision", "Operation", "CertificateOrder"}; !slices.Equal(records, want) {
		t.Errorf("records = %v, want %v", records, want)
	}

	const marker = "changed"

	configuration[0], records[0] = marker, marker

	again, againRecords := FederationObjectKinds()
	if again[0] == marker || againRecords[0] == marker {
		t.Error("FederationObjectKinds returns the slices it keeps, want copies")
	}
}
