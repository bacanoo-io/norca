// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The CSI volumes of a release. A release registers a volume that exists in
// its storage already (CSIVolume.Register), never creates one, and
// deregisters it when it leaves the release (CSIVolume.Deregister, never
// forced): the data in the storage is never touched. A volume is named by
// its namespace and ID. Its secrets are write-only, like the client secret
// of an auth method: they come with the request
// (ReleaseApplyRequest.VolumeSecrets) or stay the ones the volume has, and
// the status of the release records a keyed hash of the volume with them
// (releaseVolumeHash).

// writeOnlySecrets are the secrets of a request that the release applies and
// never stores: the OIDC client secrets of auth methods, by the name of the
// method, and the secrets of CSI volumes, by "<namespace>/<ID>".
type writeOnlySecrets struct {
	authMethods map[string]string
	volumes     map[string]structs.CSISecrets
}

// newWriteOnlySecrets returns no secrets.
func newWriteOnlySecrets() *writeOnlySecrets {
	return &writeOnlySecrets{authMethods: map[string]string{}, volumes: map[string]structs.CSISecrets{}}
}

// writeOnlySecretsOf indexes the write-only secrets of a request, whose
// release is in namespace. A secret of an auth method or a volume that is
// no resource of the request is refused.
func writeOnlySecretsOf(args *structs.ReleaseApplyRequest, namespace string) (*writeOnlySecrets, error) {
	auth, err := authMethodSecretsByName(args.AuthMethodSecrets, args.Resources)
	if err != nil {
		return nil, err
	}
	volumes, err := volumeSecretsByKey(args.VolumeSecrets, args.Resources, namespace)
	if err != nil {
		return nil, err
	}
	return &writeOnlySecrets{authMethods: auth, volumes: volumes}, nil
}

// take takes the secrets an auth method or a volume of a request carries
// itself out of it, so that they are never stored: they become the secrets
// of the request for it, unless the request has some for it already.
func (s *writeOnlySecrets) take(res *structs.ReleaseResource) {
	switch res.Type {
	case structs.ReleaseResourceACLAuthMethod:
		takeAuthMethodSecret(res, s.authMethods)
	case structs.ReleaseResourceVolume:
		v := res.Volume
		if len(v.Secrets) == 0 {
			v.Secrets = nil
			return
		}
		if _, ok := s.volumes[volumeSecretsKey(v.Namespace, v.ID)]; !ok {
			s.volumes[volumeSecretsKey(v.Namespace, v.ID)] = v.Secrets
		}
		v.Secrets = nil
	}
}

// with returns the resource to write or to compare with live: an auth
// method with the client secret of the request, else with the one it has
// (withAuthMethodSecret); a volume with the secrets of the request, else
// with the ones it has. Other resources are returned as they are.
func (s *writeOnlySecrets) with(res *structs.ReleaseResource, live *liveResource) *structs.ReleaseResource {
	switch res.Type {
	case structs.ReleaseResourceACLAuthMethod:
		return withAuthMethodSecret(res, live, s.authMethods)
	case structs.ReleaseResourceVolume:
		secrets, provided := s.volumes[volumeSecretsKey(res.Volume.Namespace, res.Volume.ID)]
		if !provided {
			if !live.exists() || len(live.res.Volume.Secrets) == 0 {
				return res
			}
			secrets = live.res.Volume.Secrets
		}
		out := res.Copy()
		out.Volume.Secrets = maps.Clone(secrets)
		return out
	}
	return res
}

// volumeSecretsKey is the key of the secrets of a volume.
func volumeSecretsKey(namespace, id string) string {
	return namespace + "/" + id
}

// volumeSecretsByKey indexes the secrets of the volumes of a request by
// "<namespace>/<ID>" (the namespace of the release when a volume or a secret
// names none), and refuses secrets for a volume that is not a resource of
// the request.
func volumeSecretsByKey(secrets []*structs.ReleaseVolumeSecret, resources []*structs.ReleaseResource,
	namespace string) (map[string]structs.CSISecrets, error) {

	volumes := map[string]bool{}
	for _, res := range resources {
		if res != nil && res.Type == structs.ReleaseResourceVolume && res.Volume != nil {
			ns := res.Volume.Namespace
			if ns == "" {
				ns = namespace
			}
			volumes[volumeSecretsKey(ns, res.Volume.ID)] = true
		}
	}
	out := map[string]structs.CSISecrets{}
	for _, s := range secrets {
		if s == nil {
			continue
		}
		if s.ID == "" {
			return nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "secrets without the ID of their volume")
		}
		ns := s.Namespace
		if ns == "" {
			ns = namespace
		}
		key := volumeSecretsKey(ns, s.ID)
		if !volumes[key] {
			return nil, structs.NewErrRPCCodedf(http.StatusBadRequest,
				"secrets for the volume %q (namespace %q), which is not a volume of the module", s.ID, ns)
		}
		out[key] = maps.Clone(s.Secrets)
	}
	return out, nil
}

// releaseVolumeSpec returns the fields of a volume a release sets: those a
// user writes into the file of norca volume register, without the fields
// the servers control (claims, allocations, the health of the plugin, the
// topologies the storage answered), and with empty lists, maps and blocks
// left out.
func releaseVolumeSpec(v *structs.CSIVolume) *structs.CSIVolume {
	out := &structs.CSIVolume{
		ID:                   v.ID,
		Name:                 v.Name,
		ExternalID:           v.ExternalID,
		Namespace:            v.Namespace,
		PluginID:             v.PluginID,
		CloneID:              v.CloneID,
		SnapshotID:           v.SnapshotID,
		RequestedCapacityMin: v.RequestedCapacityMin,
		RequestedCapacityMax: v.RequestedCapacityMax,
	}
	if len(v.Secrets) > 0 {
		out.Secrets = maps.Clone(v.Secrets)
	}
	if len(v.Parameters) > 0 {
		out.Parameters = maps.Clone(v.Parameters)
	}
	if len(v.Context) > 0 {
		out.Context = maps.Clone(v.Context)
	}
	if o := v.MountOptions; o != nil && (o.FSType != "" || len(o.MountFlags) > 0 || o.MountGroup != "") {
		out.MountOptions = o.Copy()
	}
	if t := v.RequestedTopologies; t != nil && (len(t.Required) > 0 || len(t.Preferred) > 0) {
		out.RequestedTopologies = &structs.CSITopologyRequest{}
		for _, top := range t.Required {
			out.RequestedTopologies.Required = append(out.RequestedTopologies.Required, top.Copy())
		}
		for _, top := range t.Preferred {
			out.RequestedTopologies.Preferred = append(out.RequestedTopologies.Preferred, top.Copy())
		}
	}
	for _, c := range v.RequestedCapabilities {
		if c != nil {
			capability := *c
			out.RequestedCapabilities = append(out.RequestedCapabilities, &capability)
		}
	}
	return out
}

// mergeVolume returns the fields a release sets of the volume that
// CSIVolume.Register stores when desired is registered over live:
// CSIVolume.Merge of desired over live, which keeps the name, the external
// ID and the parameters of live where desired has none and the requested
// topologies of live, and the capacity range of desired unless it has none
// (as the endpoint expands a volume). When Merge refuses desired, desired is
// returned as it is: it differs from live, and the plan says why
// (volumeCheckError).
func mergeVolume(desired, live *structs.CSIVolume) *structs.CSIVolume {
	merged := live.Copy()
	if err := merged.Merge(releaseVolumeSpec(desired)); err != nil {
		return releaseVolumeSpec(desired)
	}
	if desired.RequestedCapacityMin != 0 || desired.RequestedCapacityMax != 0 {
		merged.RequestedCapacityMin, merged.RequestedCapacityMax = desired.RequestedCapacityMin, desired.RequestedCapacityMax
	}
	return releaseVolumeSpec(merged)
}

// releaseVolumeHash is the hash of a CSI volume that the status of a release
// records, keyed as releaseAuthMethodHash is: the volume holds its secrets,
// which the release never stores, and a plain hash of it could be tried
// offline against guessed secrets.
func (m *releaseManager) releaseVolumeHash(snap *state.StateSnapshot, ref *structs.ReleaseResourceRef, vol *structs.CSIVolume) (string, error) {
	meta, err := snap.GetActiveRootKeyMeta(nil)
	if err != nil {
		return "", err
	}
	if meta == nil {
		return "", fmt.Errorf("failed to hash %s: the keyring has not been initialized yet", ref)
	}
	data, err := json.Marshal(releaseVolumeSpec(vol))
	if err != nil {
		return "", err
	}
	return m.releaseKeyedHash(ref, meta.KeyID, "norca release volume hash v1", data)
}

// applyVolume registers a volume through its endpoint: as a new volume, or
// over the volume of its ID, which the endpoint merges (CSIVolume.Merge) and
// refuses where a field can't change. With index set the register is a
// check-and-set. The volume carries its secrets already
// (writeOnlySecrets.with).
func (op *releaseOp) applyVolume(desired *structs.CSIVolume, index *uint64) (*applyResult, error) {
	out := &applyResult{}
	if err := volumeExternalIDError(desired); err != nil {
		return out, err
	}
	if err := op.volumePluginMissing(desired); err != nil {
		return out, err
	}
	vol := releaseVolumeSpec(desired)
	req := &structs.CSIVolumeRegisterRequest{Volumes: []*structs.CSIVolume{vol}, WriteRequest: op.writeRequest(vol.Namespace)}
	if index != nil {
		req.ExpectedModifyIndex = map[string]uint64{vol.ID: *index}
	}
	var reply structs.CSIVolumeRegisterResponse
	err := op.m.srv.RPC("CSIVolume.Register", req, &reply)
	if err == nil {
		out.index = reply.Index
	}
	return out, err
}

// deleteVolume deregisters a volume through its endpoint, never forced: the
// endpoint refuses a volume that allocations claim, the deletion fails with
// its message and the release keeps the volume. Deregistering forgets the
// volume; its storage and data are left as they are.
func (op *releaseOp) deleteVolume(ref *structs.ReleaseResourceRef) error {
	var reply structs.CSIVolumeDeregisterResponse
	return op.m.srv.RPC("CSIVolume.Deregister", &structs.CSIVolumeDeregisterRequest{
		VolumeIDs: []string{ref.Name}, Force: false, WriteRequest: op.writeRequest(ref.Namespace),
	}, &reply)
}

// volumeExternalIDError refuses a volume without an external ID: a release
// registers storage that exists already and never creates a volume.
func volumeExternalIDError(vol *structs.CSIVolume) error {
	if vol.ExternalID != "" {
		return nil
	}
	return fmt.Errorf("the volume %q has no external_id: a release only registers a volume that exists in its storage already, it never creates one", vol.ID)
}

// errVolumePluginMissing is the error of a volume whose CSI plugin is not
// registered.
var errVolumePluginMissing = errors.New("is not registered: a release registers a volume only with a running plugin, so the job of the plugin must run before, in another release")

// volumePluginMissing returns an error that wraps errVolumePluginMissing
// when the CSI plugin of vol is not registered.
func (op *releaseOp) volumePluginMissing(vol *structs.CSIVolume) error {
	plugin, err := op.m.srv.State().CSIPluginByID(nil, vol.PluginID)
	if err != nil {
		return err
	}
	if plugin == nil {
		return fmt.Errorf("the CSI plugin %q of the volume %q %w", vol.PluginID, vol.ID, errVolumePluginMissing)
	}
	return nil
}

// volumeCheckError returns why CSIVolume.Register would refuse vol for what
// it checks without the storage: an external ID, the validation of the
// volume, its plugin (registered, healthy, with the access modes of the
// volume; only for a token that may read plugins, as the endpoint
// requires) and, over a live volume, what can't change (CSIVolume.Merge).
func (op *releaseOp) volumeCheckError(vol *structs.CSIVolume, live *liveResource) error {
	if err := volumeExternalIDError(vol); err != nil {
		return err
	}
	spec := releaseVolumeSpec(vol)
	if err := spec.Validate(); err != nil {
		return err
	}
	aclObj, err := op.resolveACL()
	if err != nil {
		return err
	}
	if aclObj == nil || aclObj.AllowPluginRead() {
		if err := op.volumePluginMissing(spec); err != nil {
			return err
		}
		if _, err := NewCSIVolumeEndpoint(op.m.srv, nil).pluginValidateVolume(spec.Copy()); err != nil {
			return err
		}
	}
	if live.exists() {
		return live.res.Volume.Copy().Merge(spec)
	}
	return nil
}

// allowVolume reports whether aclObj has what the volume endpoints check:
// to register a volume with write (csi-write-volume in its namespace and
// to read plugins), else to read it (csi-read-volume).
func allowVolume(aclObj *acl.ACL, vol *structs.CSIVolume, write bool) bool {
	if write {
		return aclObj.AllowNsOp(vol.Namespace, acl.NamespaceCapabilityCSIWriteVolume) && aclObj.AllowPluginRead()
	}
	return aclObj.AllowNsOp(vol.Namespace, acl.NamespaceCapabilityCSIReadVolume)
}
