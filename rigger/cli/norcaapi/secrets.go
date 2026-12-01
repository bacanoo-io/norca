// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"cmp"
	"context"
	"errors"
	"net/http"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca/rigger/host"
)

// Secrets is the secret store of Norca (host.Secrets): of the namespace it
// was made for, and of the namespace a secret names (host.Secret.Namespace,
// a part of a stack that names its own).
type Secrets struct {
	client    *api.Client
	namespace string
}

var _ host.Secrets = (*Secrets)(nil)

// NewSecrets returns the secret store of the namespace.
func NewSecrets(client *api.Client, namespace string) *Secrets {
	return &Secrets{client: client, namespace: namespace}
}

// SecretOwnerLabel is the label of a secret that records the stack it is of
// (host.Secret.Owner), "<namespace>/<name>". A person hands a secret to
// another stack by setting it (norca secret put -label).
const SecretOwnerLabel = "rigger.stack"

// in is the namespace of a secret: the one it names, else that of s.
func (s *Secrets) in(namespace string) string { return cmp.Or(namespace, s.namespace) }

// Ensure creates the secret unless it exists, or replaces its items with
// Overwrite. A secret made meanwhile by another is left as it is.
func (s *Secrets) Ensure(ctx context.Context, secret host.Secret) (bool, error) {
	ns := s.in(secret.Namespace)

	items := make(map[string]string, len(secret.Items))
	for k, v := range secret.Items {
		items[k] = v.Reveal()
	}

	w := &api.SecretWrite{Items: items}

	if secret.Overwrite && secret.Replaces != nil {
		return s.replace(ctx, ns, secret, w)
	}

	if secret.Overwrite {
		_, _, err := s.client.Secrets().Write(secret.Path, w, write(ctx, ns))

		return err == nil, err
	}

	if secret.Owner != "" {
		w.Meta = &api.SecretMeta{Labels: map[string]string{SecretOwnerLabel: secret.Owner}}
	}

	_, _, err := s.client.Secrets().CheckedWrite(secret.Path, 0, w, write(ctx, ns))

	var resp api.UnexpectedResponseError
	if errors.As(err, &resp) && resp.StatusCode() == http.StatusConflict {
		// Made meanwhile by another is left as it is. Without a secret
		// there, the conflict is another one: the write failed.
		if _, readErr := s.Read(ctx, ns, secret.Path); readErr == nil {
			return false, nil
		}
	}

	return err == nil, err
}

// replace writes over the items the caller read (host.Secret.Replaces) of
// the secret in the namespace ns, checked by the index they have now.
func (s *Secrets) replace(ctx context.Context, ns string, secret host.Secret, w *api.SecretWrite) (bool, error) {
	v, _, err := s.client.Secrets().Read(secret.Path, 0, query(ctx, ns))
	if err != nil {
		return false, err
	}

	now := make(map[string]host.Sensitive, len(v.Items))
	for k, item := range v.Items {
		now[k] = host.NewSensitive(item)
	}

	if v.Secret == nil || !secret.ReplacesOnly(now) {
		return false, nil
	}

	_, _, err = s.client.Secrets().CheckedWrite(secret.Path, v.Secret.ModifyIndex, w, write(ctx, ns))

	// A conflict is a write by another since the read: this one wrote
	// nothing, which is not an error of the port.
	var resp api.UnexpectedResponseError
	if errors.As(err, &resp) && resp.StatusCode() == http.StatusConflict {
		return false, nil
	}

	return err == nil, err
}

// Read returns the items of the current version of the secret of a path in
// a namespace (empty: that of s) and its owner (SecretOwnerLabel).
func (s *Secrets) Read(ctx context.Context, namespace, path string) (host.Secret, error) {
	ns := s.in(namespace)

	v, _, err := s.client.Secrets().Read(path, 0, query(ctx, ns))
	if err != nil {
		if errors.Is(err, api.ErrSecretNotFound) {
			return host.Secret{}, errors.Join(host.ErrNotFound, err)
		}

		return host.Secret{}, notFound(err)
	}

	out := host.Secret{Namespace: ns, Path: path, Items: make(map[string]host.Sensitive, len(v.Items))}
	for k, item := range v.Items {
		out.Items[k] = host.NewSensitive(item)
	}

	if v.Secret != nil {
		out.Owner = v.Secret.Labels[SecretOwnerLabel]
	}

	return out, nil
}
