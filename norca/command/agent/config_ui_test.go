// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"testing"

	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
)

// ui.region_urls links the region switcher of the web UI to the UIs of the
// other regions: it parses from HCL and JSON, a later file adds and replaces
// regions, and every URL must be an absolute http(s) URL.
func TestConfig_UIRegionURLs(t *testing.T) {
	ci.Parallel(t)

	t.Run("parse hcl", func(t *testing.T) {
		c, err := parseConfigString(t, "ui.hcl", `
ui {
  region_urls = {
    eu-2      = "https://eu-2.example.com:4646/ui/"
    "us.east" = "http://10.0.2.11:4646"
  }
}
`)
		must.NoError(t, err)
		must.Eq(t, map[string]string{
			"eu-2":    "https://eu-2.example.com:4646/ui/",
			"us.east": "http://10.0.2.11:4646",
		}, c.UI.RegionURLs)
	})

	t.Run("parse json", func(t *testing.T) {
		c, err := parseConfigString(t, "ui.json",
			`{"ui": {"region_urls": {"eu-2": "https://eu-2.example.com:4646/ui/"}}}`)
		must.NoError(t, err)
		must.Eq(t, map[string]string{"eu-2": "https://eu-2.example.com:4646/ui/"}, c.UI.RegionURLs)
	})

	// A file whose ui block sets only region_urls (the region file of a
	// deployment) keeps the web UI on; only enabled = false turns it off.
	t.Run("a ui block without enabled keeps the UI on", func(t *testing.T) {
		for _, tc := range []struct {
			name, file, body string
			enabled          bool
		}{
			{name: "hcl", file: "region.hcl", enabled: true, body: `
ui {
  region_urls = {
    eu-2 = "https://eu-2.example.com:4646/ui/"
  }
}
`},
			{name: "json", file: "region.json", enabled: true,
				body: `{"ui": {"region_urls": {"eu-2": "https://eu-2.example.com:4646/ui/"}}}`},
			{name: "empty block", file: "empty.hcl", enabled: true, body: "ui {}\n"},
			{name: "enabled false", file: "off.hcl", enabled: false, body: "ui {\n  enabled = false\n}\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c, err := parseConfigString(t, tc.file, tc.body)
				must.NoError(t, err)
				merged := DefaultConfig().Merge(c)
				must.NotNil(t, merged.UI.Enabled)
				must.Eq(t, tc.enabled, *merged.UI.Enabled)
			})
		}
	})

	t.Run("merge", func(t *testing.T) {
		a := &Config{UI: &config.UIConfig{Enabled: pointer.Of(true), RegionURLs: map[string]string{
			"eu-2": "https://old.example.com", "us-1": "https://us-1.example.com"}}}
		b := &Config{UI: &config.UIConfig{Enabled: pointer.Of(true), RegionURLs: map[string]string{
			"eu-2": "https://eu-2.example.com", "ap-1": "https://ap-1.example.com"}}}
		merged := DefaultConfig().Merge(a).Merge(b)
		must.Eq(t, map[string]string{
			"eu-2": "https://eu-2.example.com",
			"us-1": "https://us-1.example.com",
			"ap-1": "https://ap-1.example.com",
		}, merged.UI.RegionURLs)

		// The merge copies: changing the result leaves its sources alone.
		merged.UI.RegionURLs["us-1"] = "https://changed.example.com"
		must.Eq(t, "https://us-1.example.com", a.UI.RegionURLs["us-1"])

		// No region_urls in a later file keeps the earlier ones.
		kept := merged.Merge(&Config{UI: &config.UIConfig{Enabled: pointer.Of(true)}})
		must.MapLen(t, 3, kept.UI.RegionURLs)
	})

	t.Run("validate", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			urls map[string]string
			err  string
		}{
			{name: "none"},
			{name: "https and http", urls: map[string]string{
				"eu-2": "https://eu-2.example.com:4646/ui/", "us-1": "http://10.0.2.11:4646"}},
			{name: "own region listed", urls: map[string]string{"global": "https://global.example.com"}},
			{name: "empty region", urls: map[string]string{"": "https://x.example.com"},
				err: "ui.region_urls: a region name is empty"},
			{name: "relative", urls: map[string]string{"eu-2": "/ui/"},
				err: `ui.region_urls: the URL of region "eu-2" ("/ui/") is not an absolute http or https URL`},
			{name: "other scheme", urls: map[string]string{"eu-2": "javascript:alert(1)"},
				err: `ui.region_urls: the URL of region "eu-2" ("javascript:alert(1)") is not an absolute http or https URL`},
			{name: "no host", urls: map[string]string{"eu-2": "https://"},
				err: `ui.region_urls: the URL of region "eu-2" ("https://") is not an absolute http or https URL`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := (&config.UIConfig{RegionURLs: tc.urls}).Validate()
				if tc.err == "" {
					must.NoError(t, err)
					return
				}
				must.EqError(t, err, tc.err)
			})
		}
	})

	t.Run("agent refuses a bad URL", func(t *testing.T) {
		mui := cli.NewMockUi()
		cmd := &Command{Ui: mui}
		conf := DefaultConfig().Merge(&Config{
			DataDir: t.TempDir(),
			Client:  &ClientConfig{Enabled: true},
			UI:      &config.UIConfig{Enabled: pointer.Of(true), RegionURLs: map[string]string{"eu-2": "ftp://x"}},
		})
		must.False(t, cmd.IsValidConfig(conf, DefaultConfig()))
		must.StrContains(t, mui.ErrorWriter.String(), `the URL of region "eu-2"`)
	})
}
