// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package getter

import (
	"sync"

	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/interfaces"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
)

// New creates a Sandbox with the given ArtifactConfig.
func New(ac *config.ArtifactConfig, logger hclog.Logger) *Sandbox {
	return &Sandbox{
		logger: logger.Named("artifact"),
		ac:     ac,
	}
}

// A Sandbox is used to download artifacts.
type Sandbox struct {
	logger hclog.Logger
	ac     *config.ArtifactConfig

	// staging has the names of the staging directories in use (Norca).
	staging sync.Map
}

func (s *Sandbox) Get(env interfaces.EnvReplacer, artifact *structs.TaskArtifact) error {
	s.logger.Debug("get", "source", artifact.GetterSource, "destination", artifact.RelativeDest)

	source, err := getURL(env, artifact)
	if err != nil {
		return err
	}

	destination, err := getDestination(env, artifact)
	if err != nil {
		return err
	}

	mode := getMode(artifact)
	headers := getHeaders(env, artifact)
	allocDir, taskDir := getWritableDirs(env)

	params := &parameters{
		// downloader configuration
		HTTPReadTimeout:             s.ac.HTTPReadTimeout,
		HTTPMaxBytes:                s.ac.HTTPMaxBytes,
		GCSTimeout:                  s.ac.GCSTimeout,
		GitTimeout:                  s.ac.GitTimeout,
		HgTimeout:                   s.ac.HgTimeout,
		S3Timeout:                   s.ac.S3Timeout,
		DecompressionLimitFileCount: s.ac.DecompressionLimitFileCount,
		DecompressionLimitSize:      s.ac.DecompressionLimitSize,
		DisableFilesystemIsolation:  s.ac.DisableFilesystemIsolation,
		SetEnvironmentVariables:     s.ac.SetEnvironmentVariables,

		// artifact configuration
		Mode:        mode,
		Source:      source,
		Destination: destination,
		Headers:     headers,

		// task filesystem
		AllocDir: allocDir,
		TaskDir:  taskDir,
	}

	return s.download(params)
}
