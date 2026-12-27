// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package getter

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/hashicorp/go-getter"
	"github.com/shoenig/go-landlock"
	"github.com/shoenig/test/must"
)

// TestSandbox_runCmd_filesystemIsolation checks that the kernel keeps the download
// process, and the git that it starts, in the directories of the allocation. The
// destination is given to the process as it is, past the checks before it.
func TestSandbox_runCmd_filesystemIsolation(t *testing.T) {
	ci.Parallel(t)
	if !landlock.Available() {
		t.Skip("Test requires landlock support in the kernel")
	}

	url := serveArtifacts(t, map[string][]byte{
		"greeting.txt": []byte("hello"),
		"bundle.zip":   zipOf(t, bundle),
	})

	for _, tc := range []struct {
		name        string
		source      string
		git         bool
		destination func(other testAlloc) string
		written     string // a file of the other allocation once the write is allowed
	}{
		{
			name:        "new file",
			source:      url + "/greeting.txt",
			destination: func(o testAlloc) string { return filepath.Join(o.task, "local") },
			written:     "web/local/greeting.txt",
		},
		{
			name:        "existing file",
			source:      url + "/greeting.txt",
			destination: func(o testAlloc) string { return filepath.Join(o.shared, "data") },
			written:     "alloc/data/greeting.txt",
		},
		{
			name:        "archive in a new directory",
			source:      url + "/bundle.zip",
			destination: func(o testAlloc) string { return filepath.Join(o.dir, "new") },
			written:     "new/README.md",
		},
		{
			name:        "git repository in a new directory",
			source:      "git::" + url + "/bundle.git",
			git:         true,
			destination: func(o testAlloc) string { return filepath.Join(o.dir, "new") },
			written:     "new/README.md",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.git {
				requireGit(t)
			}
			own, other := newTestAlloc(t), newTestAlloc(t)
			must.NoError(t, os.WriteFile(filepath.Join(other.shared, "data", "greeting.txt"), []byte("other"), 0o644))
			before := readTree(t, other.dir)

			sbox := New(artifactConfig(30*time.Second), testlog.HCLogger(t))
			params := &parameters{
				HTTPReadTimeout: 30 * time.Second,
				HTTPMaxBytes:    1e6,
				GitTimeout:      30 * time.Second,
				Mode:            getter.ClientModeAny,
				Source:          tc.source,
				Destination:     tc.destination(other),
				AllocDir:        own.dir,
				TaskDir:         own.task,
			}
			err := sbox.runCmd(params)
			must.Error(t, err)
			must.StrContains(t, strings.ToLower(err.Error()), "permission denied")
			must.Eq(t, before, readTree(t, other.dir))

			// Without the isolation nothing else stops the same write, so it was the
			// kernel that did.
			params.DisableFilesystemIsolation = true
			must.NoError(t, sbox.runCmd(params))
			after := readTree(t, other.dir)
			must.MapContainsKey(t, after, tc.written)
			must.NotEq(t, "other", after[tc.written])
		})
	}
}
