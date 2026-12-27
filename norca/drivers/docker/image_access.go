// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/distribution/reference"
	docker "github.com/fsouza/go-dockerclient"

	nstructs "github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// With verify_image_access a task runs only an image that the registry gives it now. The
// name of an image on the node does not show that, and it can belong to another image than
// in the registry. For that reason the registry is asked for the digest that the name has,
// and the image with this digest is what runs: that of the node, or else a pull.

// registryTimeout is how long the registry may take to answer. A task that waits for it
// can't be stopped.
const registryTimeout = 30 * time.Second

// verifiedImage returns the ID of the image of the task as the registry has it, when the
// registry gives it to the task.
func (d *Driver) verifiedImage(task *drivers.TaskConfig, driverConfig *TaskConfig, client *docker.Client) (string, error) {
	image := driverConfig.Image
	// 64 digits are never the name of an image, and fewer without sha256: can be one
	if id := hexID.FindStringSubmatch(image); id != nil && (id[1] != "" || len(id[2]) == 64) {
		return "", fmt.Errorf("the image %q is given by its ID, for which no registry can be asked: verify_image_access of the docker plugin needs its name, or its name and digest", image)
	}
	repo, tag := parseDockerImage(image)
	named, err := reference.ParseNormalizedNamed(dockerImageRef(repo, tag))
	if err != nil {
		return "", fmt.Errorf("invalid image name %q, which verify_image_access of the docker plugin can't check: %w", image, err)
	}
	auth, err := d.registryAuth(driverConfig, repo)
	if err != nil {
		return "", err
	}
	verified, err := askRegistry(client, named, auth, registryTimeout)
	if err != nil {
		return "", err
	}

	// The repository counts too: Docker has it from a pull, for which the registry has
	// shown the content.
	if found, err := client.InspectImage(verified); err == nil && slices.Contains(found.RepoDigests, verified) {
		d.coordinator.IncrementImageReference(found.ID, verified, task.ID)
		return found.ID, nil
	}
	return d.pullImage(task, driverConfig, verified, auth)
}

// askRegistry returns the name of the image with the digest that it has in the registry
// now. The Docker daemon asks for it, with its own certificates, proxy and mirrors, as for
// a pull. The error is final when the registry does not give the image.
func askRegistry(client *docker.Client, image reference.Named, auth *docker.AuthConfiguration, limit time.Duration) (string, error) {
	// The call of the client takes no credentials and no time limit
	header := ""
	if !authIsEmpty(auth) {
		b, err := json.Marshal(auth)
		if err != nil {
			return "", err
		}
		header = base64.URLEncoding.EncodeToString(b)
	}
	asking := *client
	asking.HTTPClient = &http.Client{Timeout: limit, Transport: &withRegistryAuth{client.HTTPClient.Transport, header}}

	name := reference.FamiliarString(image)
	answer, err := asking.InspectDistribution(name)
	if err != nil {
		if refusesImage(err) {
			return "", nstructs.NewRecoverableError(fmt.Errorf("the registry does not give this task the image %q, which verify_image_access of the docker plugin asks for: %w", name, err), false)
		}
		return "", nstructs.NewRecoverableError(fmt.Errorf("the registry could not be asked whether this task may have the image %q: %w", name, err), true)
	}
	digest := answer.Descriptor.Digest
	if err := digest.Validate(); err != nil {
		return "", nstructs.NewRecoverableError(fmt.Errorf("the registry told no digest of the image %q: %w", name, err), true)
	}
	verified, err := reference.WithDigest(reference.TrimNamed(image), digest)
	if err != nil {
		return "", err
	}
	return reference.FamiliarString(verified), nil
}

// withRegistryAuth adds the credentials for a registry to the requests to the daemon.
type withRegistryAuth struct {
	http.RoundTripper
	header string
}

func (t *withRegistryAuth) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.header != "" {
		r = r.Clone(r.Context())
		r.Header.Set("X-Registry-Auth", t.header)
	}
	return t.RoundTripper.RoundTrip(r)
}

// registryRefusal finds in an error of the daemon that the registry has refused the
// credentials: Docker gives some of these answers the status 500.
var registryRefusal = regexp.MustCompile(`(^|: )(unauthorized: |denied: |no basic auth credentials)`)

// refusesImage tells whether the error is an answer that asking again does not change. A
// registry says of an image that it may not name that there is none.
func refusesImage(err error) bool {
	var answer *docker.Error
	if !errors.As(err, &answer) {
		return false
	}
	switch answer.Status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return true
	}
	return registryRefusal.MatchString(answer.Message)
}
