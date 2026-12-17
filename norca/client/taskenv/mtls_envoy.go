// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskenv

import (
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The defaults of the Envoy image and log level that the node meta keys
// structs.MTLSEnvoy*Meta override: the official image, at a pinned release.
// Node meta overrides every part, so air-gapped clusters can use a mirror and
// pin a digest.
const (
	DefaultMTLSEnvoyRegistry   = "docker.io"
	DefaultMTLSEnvoyRepository = "envoyproxy/envoy"
	DefaultMTLSEnvoyTag        = "v1.40.1"
	DefaultMTLSEnvoyLogLevel   = "info"
)

// MTLSEnvoyImage returns the Envoy image from the node attributes (meta keys
// carry the "meta." prefix): the image meta if set and not empty, otherwise
// the image built from the registry, repository, tag and digest meta with
// their defaults. A part set to the empty string is left out.
func MTLSEnvoyImage(nodeAttrs map[string]string) string {
	meta := func(key, def string) string {
		if v, ok := nodeAttrs[nodeMetaPrefix+key]; ok {
			return v
		}
		return def
	}
	if image := meta(structs.MTLSEnvoyImageMeta, ""); image != "" {
		return image
	}
	image := meta(structs.MTLSEnvoyRepositoryMeta, DefaultMTLSEnvoyRepository)
	if registry := meta(structs.MTLSEnvoyRegistryMeta, DefaultMTLSEnvoyRegistry); registry != "" {
		image = strings.TrimSuffix(registry, "/") + "/" + image
	}
	if tag := meta(structs.MTLSEnvoyTagMeta, DefaultMTLSEnvoyTag); tag != "" {
		image += ":" + tag
	}
	if digest := meta(structs.MTLSEnvoyDigestMeta, ""); digest != "" {
		image += "@" + digest
	}
	return image
}

// MTLSEnvoyLogLevel returns the Envoy log level from the node attributes: the
// log level meta if set and not empty, otherwise "info".
func MTLSEnvoyLogLevel(nodeAttrs map[string]string) string {
	if v := nodeAttrs[nodeMetaPrefix+structs.MTLSEnvoyLogLevelMeta]; v != "" {
		return v
	}
	return DefaultMTLSEnvoyLogLevel
}

// setMTLSEnvoyDefaults fills the Envoy image and log level meta of the node
// attributes when the node does not set them (or sets them empty), so that
// ${meta.norca.mtls.envoy_image} and ${meta.norca.mtls.envoy_log_level}
// interpolate to the same values in every task as in the injected Envoy
// tasks. Node meta that is set is kept.
func setMTLSEnvoyDefaults(nodeAttrs map[string]string) {
	imageKey := nodeMetaPrefix + structs.MTLSEnvoyImageMeta
	if nodeAttrs[imageKey] == "" {
		nodeAttrs[imageKey] = MTLSEnvoyImage(nodeAttrs)
	}
	logLevelKey := nodeMetaPrefix + structs.MTLSEnvoyLogLevelMeta
	if nodeAttrs[logLevelKey] == "" {
		nodeAttrs[logLevelKey] = MTLSEnvoyLogLevel(nodeAttrs)
	}
}
