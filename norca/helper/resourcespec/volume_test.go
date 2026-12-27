// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package resourcespec

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/shoenig/test/must"
)

func TestParseCSIVolume(t *testing.T) {
	t.Parallel()

	src := `
id          = "data"
name        = "data volume"
namespace   = "prod"
type        = "csi"
external_id = "vol-0123"
plugin_id   = "ebs"

capacity_min = "10 GiB"
capacity_max = 20000000000

capability {
  access_mode     = "single-node-writer"
  attachment_mode = "file-system"
}

capability {
  access_mode     = "single-node-reader-only"
  attachment_mode = "block-device"
}

mount_options {
  fs_type     = "ext4"
  mount_flags = ["noatime", "ro"]
}

secrets {
  password = "s3cret"
}

parameters = {
  type = "gp3"
}

context {
  zone = "a"
}

topology_request {
  required {
    topology { segments { rack = "R1" } }
    topology {
      segments {
        rack = "R2"
        zone = "eu-1"
      }
    }
  }
  preferred {
    topology {}
  }
}
`
	vol, err := ParseCSIVolume([]byte(src))
	must.NoError(t, err)
	must.Eq(t, &api.CSIVolume{
		ID: "data", Name: "data volume", Namespace: "prod", ExternalID: "vol-0123", PluginID: "ebs",
		RequestedCapacityMin: 10 << 30, RequestedCapacityMax: 20000000000,
		RequestedCapabilities: []*api.CSIVolumeCapability{
			{AccessMode: api.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: api.CSIVolumeAttachmentModeFilesystem},
			{AccessMode: api.CSIVolumeAccessModeSingleNodeReader, AttachmentMode: api.CSIVolumeAttachmentModeBlockDevice},
		},
		MountOptions: &api.CSIMountOptions{FSType: "ext4", MountFlags: []string{"noatime", "ro"}},
		Secrets:      api.CSISecrets{"password": "s3cret"},
		Parameters:   map[string]string{"type": "gp3"},
		Context:      map[string]string{"zone": "a"},
		RequestedTopologies: &api.CSITopologyRequest{Required: []*api.CSITopology{
			{Segments: map[string]string{"rack": "R1"}},
			{Segments: map[string]string{"rack": "R2", "zone": "eu-1"}},
		}},
	}, vol)
}

func TestParseCSIVolume_JSON(t *testing.T) {
	t.Parallel()

	vol, err := ParseCSIVolume([]byte(`{"id": "data", "type": "CSI", "plugin_id": "ebs", "external_id": "vol-1",
  "capability": [{"access_mode": "single-node-writer", "attachment_mode": "file-system"}],
  "secrets": {"password": "s3cret"}}`))
	must.NoError(t, err)
	must.Eq(t, "data", vol.ID)
	must.Eq(t, api.CSISecrets{"password": "s3cret"}, vol.Secrets)
	must.Len(t, 1, vol.RequestedCapabilities)
}

func TestParseCSIVolume_Invalid(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, src, err string
	}{
		{"no type", `id = "a"`, `has no type`},
		{"host volume", `type = "host"`, `of the type "host"`},
		{"unknown attribute", "type = \"csi\"\nsize = 1", `no attribute or block size`},
		{"twice", "type = \"csi\"\nid = \"a\"\nid = \"b\"", `id is written twice`},
		{"mount group", "type = \"csi\"\nmount_options { mount_group = \"10\" }", `mount_options has no attribute mount_group`},
		{"capability field", "type = \"csi\"\ncapability { mode = \"x\" }", `capability has no attribute mode`},
		{"size", "type = \"csi\"\ncapacity_min = \"ten\"", `invalid capacity_min`},
		{"unit", "type = \"csi\"\ncapacity_max = \"10 parsecs\"", `unknown unit`},
		{"label", "type = \"csi\"\nsecrets \"x\" { a = \"b\" }", `takes no label`},
		{"flags", "type = \"csi\"\nmount_options { mount_flags = \"ro\" }", `not a list of strings`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseCSIVolume([]byte(tc.src))
			must.ErrorContains(t, err, tc.err)
		})
	}
}

func TestParseByteSize(t *testing.T) {
	t.Parallel()

	cases := map[string]int64{
		"":               0,
		"512":            512,
		"1k":             1000,
		"1 KiB":          1024,
		"10 MiB":         10 << 20,
		"1G":             1e9,
		"1.5GB":          1.5e9,
		"2gib":           2 << 30,
		"2,000":          2000,
		"1,234,567.5 kB": 1234567500,
		"1 TB":           1e12,
		" 3 tib ":        3 << 40,
	}
	for text, want := range cases {
		got, err := ParseByteSize(text)
		must.NoError(t, err, must.Sprint(text))
		must.Eq(t, want, got, must.Sprint(text))
	}
	for _, text := range []string{"x", "1 xb", "-1", "99999999 EiB",
		// A comma before the decimals would change the size.
		"1,5GB", "1,50 GB", "0,500 GB", "1,2345", "1000,000", "1.5,000", "1,,000", ",500", "1,"} {
		_, err := ParseByteSize(text)
		must.Error(t, err, must.Sprint(text))
	}
}
