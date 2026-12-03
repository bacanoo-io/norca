// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
)

// The files of the volume and operator kinds of the tests.
const (
	dataVolumeFile = "data.volume.hcl"
	schedulerFile  = "cluster.scheduler.hcl"
	autopilotFile  = "cluster.autopilot.hcl"
)

// dataVolume is a volume in the format of norca volume register.
const dataVolume = `volume "data" {
  id          = "data-${rigger.release}"
  name        = "data of ${rigger.release}"
  type        = "csi"
  plugin_id   = "hostpath"
  external_id = "vol-0123"

  capacity_min = "10 GiB"

  capability {
    access_mode     = "single-node-writer"
    attachment_mode = "file-system"
  }

  mount_options {
    fs_type     = "ext4"
    mount_flags = ["noatime"]
  }

  parameters {
    pool = "fast"
  }

  topology_request {
    required {
      topology {
        segments {
          zone = "eu-1a"
        }
      }
    }
  }
%s}
`

// A CSI volume of a module is decoded as norca volume register reads its
// file, in the namespace of the release unless it names one, and named by
// its id, else by the name of the resource.
func TestResourceDecoder_Volume(t *testing.T) {
	t.Parallel()

	r, diags := mapped(t, dataVolumeFile, strings.Replace(dataVolume, "%s", "", 1))
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	want := &api.CSIVolume{
		ID: "data-" + install.Release, Name: "data of " + install.Release, Namespace: install.Namespace,
		PluginID: "hostpath", ExternalID: "vol-0123", RequestedCapacityMin: 10 << 30,
		RequestedCapabilities: []*api.CSIVolumeCapability{{
			AccessMode: api.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: api.CSIVolumeAttachmentModeFilesystem,
		}},
		MountOptions: &api.CSIMountOptions{FSType: "ext4", MountFlags: []string{"noatime"}},
		Parameters:   map[string]string{"pool": "fast"},
		RequestedTopologies: &api.CSITopologyRequest{
			Required: []*api.CSITopology{{Segments: map[string]string{"zone": "eu-1a"}}},
		},
	}
	if !reflect.DeepEqual(r.Volume, want) {
		t.Errorf("volume = %+v, want %+v", r.Volume, want)
	}

	unnamed, diags := mapped(t, dataVolumeFile,
		"volume \"data\" {\n  type      = \"csi\"\n  namespace = \"storage\"\n  plugin_id = \"hostpath\"\n}\n")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	if unnamed.Volume.ID != "data" || unnamed.Volume.Name != "" || unnamed.Volume.Namespace != "storage" {
		t.Errorf("volume = %+v, want the ID data in the namespace storage", unnamed.Volume)
	}
}

// The secrets of a volume are always secrets of the release: a sensitive
// module variable, a plain value and a null one (not given). They are never
// in the spec of the resource; the request carries them next to it.
func TestApplyRequest_VolumeSecrets(t *testing.T) {
	t.Parallel()

	req, err := applyRequest(t, map[string]string{
		variablesFile: "variable \"x\" {\n  type      = string\n  default   = \"vol-s3cret\"\n  sensitive = true\n}\n\n" +
			"variable \"none\" {\n  type    = string\n  default = null\n}\n",
		dataVolumeFile: strings.Replace(dataVolume, "%s",
			"\n  secrets {\n    key   = var.x\n    user  = \"plain-user\"\n    other = var.none\n  }\n", 1),
	})
	if err != nil {
		t.Fatal(err)
	}

	want := []*api.ReleaseVolumeSecret{{
		Namespace: install.Namespace, ID: "data-" + install.Release,
		Secrets: api.CSISecrets{"key": "vol-s3cret", "user": "plain-user"},
	}}
	if !reflect.DeepEqual(req.VolumeSecrets, want) {
		t.Errorf("volume secrets = %+v, want %+v", req.VolumeSecrets, want)
	}

	data, err := json.Marshal(req.Resources)
	if err != nil {
		t.Fatal(err)
	}

	for _, s := range []string{"vol-s3cret", "plain-user"} {
		if strings.Contains(string(data), s) {
			t.Errorf("the resources of the request hold the secret %q: %s", s, data)
		}
	}

	if req.Resources[0].Volume.Secrets != nil {
		t.Errorf("the volume has secrets: %v", req.Resources[0].Volume.Secrets)
	}

	// The secrets as an object.
	req, err = applyRequest(t, map[string]string{
		variablesFile:  "variable \"x\" {\n  type      = string\n  default   = \"vol-s3cret\"\n  sensitive = true\n}\n",
		dataVolumeFile: strings.Replace(dataVolume, "%s", "\n  secrets = {\n    key = var.x\n  }\n", 1),
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(req.VolumeSecrets) != 1 || req.VolumeSecrets[0].Secrets["key"] != "vol-s3cret" {
		t.Errorf("volume secrets = %+v", req.VolumeSecrets)
	}
}

// A sensitive value elsewhere in a volume is refused without its value; so
// are a dynamic secrets block, secrets written twice, a runtime value.
func TestResourceDecoder_VolumeInvalid(t *testing.T) {
	t.Parallel()

	sensitive := "variable \"x\" {\n  type      = string\n  default   = \"leaked-s3cret\"\n  sensitive = true\n}\n"

	tests := []struct {
		name, vars, src, expected string
	}{
		{
			name: "a sensitive value outside the secrets", vars: sensitive,
			src:      strings.Replace(dataVolume, "%s", "\n  context {\n    token = var.x\n  }\n", 1),
			expected: "A sensitive value can't be used",
		},
		{
			name: "a dynamic secrets block", vars: sensitive,
			src: strings.Replace(dataVolume, "%s",
				"\n  dynamic \"secrets\" {\n    for_each = [1]\n    content {\n      key = var.x\n    }\n  }\n", 1),
			expected: "not a dynamic block",
		},
		{
			name: "secrets twice", vars: sensitive,
			src:      strings.Replace(dataVolume, "%s", "\n  secrets {\n    a = var.x\n  }\n  secrets {\n    b = \"c\"\n  }\n", 1),
			expected: "written once",
		},
		{
			name: "a secret that is no string", vars: sensitive,
			src:      strings.Replace(dataVolume, "%s", "\n  secrets {\n    a = [var.x]\n  }\n", 1),
			expected: "is a string known at install time",
		},
		{
			name: "another type", src: strings.Replace(strings.Replace(dataVolume, "%s", "", 1), `"csi"`, `"host"`, 1),
			expected: `of the type "host"`,
		},
		{
			name: "an unknown attribute", src: strings.Replace(dataVolume, "%s", "\n  size = 1\n", 1),
			expected: "no attribute or block size",
		},
		{
			name: "a copy without an id", src: "volume \"data\" {\n  count     = 1\n  type      = \"csi\"\n  plugin_id = \"p\"\n}\n",
			expected: "writes its id",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			files := map[string]string{dataVolumeFile: tt.src}
			if tt.vars != "" {
				files[variablesFile] = tt.vars
			}

			err := applyRequestError(t, files)
			if err == "" || !strings.Contains(err, tt.expected) {
				t.Errorf("error = %q, want it to contain %q", err, tt.expected)
			}

			if strings.Contains(err, "leaked-s3cret") {
				t.Errorf("the error shows the sensitive value: %q", err)
			}
		})
	}
}

// The scheduler and the autopilot configuration are owned in part: the
// request names the fields their blocks set, a field of preemption_config
// as preemption_config.<name>, with their values; a null attribute is not
// set. They have no label.
func TestReleaseResource_OperatorConfigFormat(t *testing.T) {
	t.Parallel()

	req, err := applyRequest(t, map[string]string{
		variablesFile: "variable \"algorithm\" {\n  type    = string\n  default = null\n}\n",
		schedulerFile: `scheduler_config {
  memory_oversubscription_enabled = true
  scheduler_algorithm             = var.algorithm

  preemption_config {
    batch_scheduler_enabled = true
  }
}
`,
		autopilotFile: `autopilot_config {
  last_contact_threshold = "300ms"
  max_trailing_logs      = 500
  target_voters          = 3
  standby_cooldown       = "2m"
}
`,
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(req.Resources) != 2 {
		t.Fatalf("resources = %+v", req.Resources)
	}

	sched := req.Resources[0].SchedulerConfig

	wantSched := &api.ReleaseSchedulerConfig{
		Fields: []string{"memory_oversubscription_enabled", "preemption_config.batch_scheduler_enabled"},
		Config: &api.SchedulerConfiguration{
			MemoryOversubscriptionEnabled: true, PreemptionConfig: api.PreemptionConfig{BatchSchedulerEnabled: true},
		},
	}
	if !reflect.DeepEqual(sched, wantSched) {
		t.Errorf("scheduler configuration = %+v, want %+v", sched, wantSched)
	}

	pilot := req.Resources[1].AutopilotConfig

	wantPilot := &api.ReleaseAutopilotConfig{
		Fields: []string{"last_contact_threshold", "max_trailing_logs", "standby_cooldown", "target_voters"},
		Config: &api.ReleaseAutopilotSettings{
			LastContactThreshold: 300 * time.Millisecond, MaxTrailingLogs: 500, TargetVoters: 3, StandbyCooldown: 2 * time.Minute,
		},
	}
	if !reflect.DeepEqual(pilot, wantPilot) {
		t.Errorf("autopilot configuration = %+v %+v, want %+v %+v", pilot, pilot.Config, wantPilot, wantPilot.Config)
	}
}

// What the operator endpoints do not take is refused.
func TestReleaseResource_OperatorConfigInvalid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, file, src, expected string
	}{
		{"an unknown field", autopilotFile, "autopilot_config {\n  quorum = 3\n}\n", "unknown attribute quorum"},
		{"an index", schedulerFile, "scheduler_config {\n  modify_index = 3\n}\n", "set by the servers"},
		{"no field", schedulerFile, "scheduler_config {\n  preemption_config {}\n}\n", "sets no field"},
		{"a duration", autopilotFile, "autopilot_config {\n  standby_cooldown = \"soon\"\n}\n", "StandbyCooldown"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := applyRequestError(t, map[string]string{tt.file: tt.src})
			if err == "" || !strings.Contains(err, tt.expected) {
				t.Errorf("error = %q, want it to contain %q", err, tt.expected)
			}
		})
	}
}
