// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/resourcespec"
	"github.com/hashicorp/hcl"
	"github.com/shoenig/test/must"
)

// The decoder of the volumes of a release (resourcespec.ParseCSIVolume,
// which Rigger uses) reads the files of norca volume register as the
// command does: the same files give the same volume.
func TestCSIVolumeDecode_ReleaseParity(t *testing.T) {
	ci.Parallel(t)

	files := map[string]string{
		"registration": `
id          = "pg-data"
name        = "postgres data"
namespace   = "db"
type        = "csi"
plugin_id   = "hostpath"
external_id = "0b2c7f0e-pg"

capability {
  access_mode     = "single-node-writer"
  attachment_mode = "file-system"
}

mount_options {
  fs_type     = "xfs"
  mount_flags = ["noatime"]
}

secrets {
  username = "csi"
  token    = "t0ken"
}

parameters {
  pool = "fast"
}

context {
  share = "/exports/pg"
}
`,
		"capacities and topologies": `
id           = "logs"
type         = "csi"
plugin_id    = "nfs"
external_id  = "logs-1"
capacity_min = "5 GiB"
capacity_max = "1T"

capability {
  access_mode     = "multi-node-multi-writer"
  attachment_mode = "file-system"
}

capability {
  access_mode     = "multi-node-reader-only"
  attachment_mode = "file-system"
}

topology_request {
  required {
    topology { segments { zone = "eu-1a" } }
  }
  preferred {
    topology {
      segments {
        zone = "eu-1b"
        rack = "r7"
      }
    }
  }
}
`,
		"sizes and empty values": `
id           = "scratch"
type         = "csi"
plugin_id    = "local"
external_id  = "scratch-0"
capacity_min = ""
capacity_max = 1048576

capability {
  access_mode     = "single-node-reader-only"
  attachment_mode = "block-device"
}

topology_request {
  preferred {
    topology {}
    topology { segments {} }
  }
}
`,
		"map attributes": `
id          = "cache"
type        = "csi"
plugin_id   = "local"
external_id = "cache-0"
snapshot_id = "snap-1"
clone_id    = ""

parameters = {
  tier = "hot"
}

capability {
  access_mode     = "single-node-writer"
  attachment_mode = "file-system"
}
`,
		"json": `{
  "id": "blob",
  "type": "csi",
  "plugin_id": "s3",
  "external_id": "bucket-1",
  "capacity_min": "1 MB",
  "secrets": {"key": "k3y"},
  "capability": [
    {"access_mode": "multi-node-multi-writer", "attachment_mode": "file-system"}
  ]
}`,
	}

	for name, src := range files {
		t.Run(name, func(t *testing.T) {
			root, err := hcl.ParseString(src)
			must.NoError(t, err)
			want, err := csiDecodeVolume(root)
			must.NoError(t, err)

			got, err := resourcespec.ParseCSIVolume([]byte(src))
			must.NoError(t, err)
			must.Eq(t, want, got)
		})
	}
}
