// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// configurationObjectKinds are the built-in kinds of object a configuration
// package may carry, as "group/Kind": what every region of a federation has
// alike. A kind of another group with one of these names is an operator's
// own kind and is allowed only through AllowedKinds.
var configurationObjectKinds = []string{
	"norca.io/Tenant", "norca.io/CertificateIssuer", "norca.io/Certificate",
	"norca.io/NodeProvider", "norca.io/NodeGroup", "rigger.norca.io/Registry",
}

// refusedObjectKinds are the built-in kinds of object a package may not
// carry, as "group/Kind": the record kinds, which hold what happened in one
// cluster, and the kinds of volumes, which act on the volumes of one region.
// They are refused by name in any group.
var refusedObjectKinds = []string{
	"rigger.norca.io/Release", "rigger.norca.io/ReleaseRevision", "rigger.norca.io/Operation",
	"norca.io/CertificateOrder", "norca.io/VolumeSnapshotSchedule", "norca.io/CSIVolumeRequest",
}

// FederationObjectKinds returns the built-in object kinds a package may
// carry and the kinds it may not (the record kinds and the per-region volume
// kinds), each as "group/Kind", as copies.
func FederationObjectKinds() (configuration, records []string) {
	return slices.Clone(configurationObjectKinds), slices.Clone(refusedObjectKinds)
}

// kindName returns the Kind of a "group/Kind" reference.
func kindName(ref string) string {
	return ref[strings.LastIndex(ref, "/")+1:]
}

// FederationFields checks the fields of the resources of a configuration
// package as Norca's API types hold them (host.FederationFieldChecker).
type FederationFields struct {
	// AllowedKinds are the kinds of object, besides the configuration
	// ones, a package may carry (a kind the federation defines itself, as
	// DNSRecord), by name in any group. A refused kind is refused even when
	// listed.
	AllowedKinds []string
}

var _ host.FederationFieldChecker = FederationFields{}

// CheckFederationFields returns why r may not be in a configuration
// package, nil when it may. A scheduler configuration may set neither the
// switch that rejects job registration nor the one that pauses the
// evaluation broker, whatever the value: each region sets them itself. An
// auth method may not carry its OIDC client secret. An
// object must be of a configuration kind or of one of AllowedKinds; a kind
// of neither list is not classified and is refused. Every other kind is
// not checked here.
func (f FederationFields) CheckFederationFields(r resource.Resource) error {
	if r.Kind == resource.KindSchedulerConfig {
		return checkFederationScheduler(r)
	}

	if r.Kind == resource.KindACLAuthMethod {
		return checkFederationAuthMethod(r)
	}

	if r.Kind == resource.KindObject {
		return f.checkFederationObject(r)
	}

	return nil
}

// decodeFederation decodes the spec of r as the release API takes it.
func decodeFederation(r resource.Resource) (*api.ReleaseResource, error) {
	out := &api.ReleaseResource{Type: string(r.Kind)}
	target := payloads[r.Kind](out)

	if err := decodeSpec(r, target); err != nil {
		return nil, fmt.Errorf("%s %s: %w", r.Kind, r.Name, err)
	}

	return out, nil
}

// schedulerSwitches are the fields of the scheduler configuration that stop
// scheduling in a region, by their names in the block, with what each
// stops: an operator sets one during an incident in that region.
var schedulerSwitches = map[string]string{
	"reject_job_registration": "job registration",
	"pause_eval_broker":       "the evaluation broker",
}

// checkFederationScheduler refuses a scheduler configuration that names one
// of the two switches that stop scheduling, whatever the value: the release
// owns every field its block sets (operatorConfig), so one set to false is
// written back over what an operator of a region set during an incident.
func checkFederationScheduler(r resource.Resource) error {
	out := &api.ReleaseResource{Type: string(r.Kind)}
	payloads[r.Kind](out)

	if err := operatorConfig(r, out); err != nil {
		return fmt.Errorf("%s %s: %w", r.Kind, r.Name, err)
	}

	for _, field := range out.SchedulerConfig.Fields {
		if what, ok := schedulerSwitches[field]; ok {
			return fmt.Errorf("%s %s: %s is set; a package may not set the switch of %s, which each region sets itself",
				r.Kind, r.Name, field, what)
		}
	}

	return nil
}

// checkFederationAuthMethod refuses an OIDC client secret in the spec.
func checkFederationAuthMethod(r resource.Resource) error {
	out, err := decodeFederation(r)
	if err != nil {
		return err
	}

	if m := out.ACLAuthMethod; m != nil && m.Config != nil && m.Config.OIDCClientSecret != "" {
		return fmt.Errorf("%s %s: oidc_client_secret is set; a package may not carry a secret", r.Kind, r.Name)
	}

	return nil
}

// checkFederationObject allows the configuration kinds, matched by group and
// name, and AllowedKinds, matched by name. A refused name is refused in any
// group.
func (f FederationFields) checkFederationObject(r resource.Resource) error {
	out, err := decodeFederation(r)
	if err != nil {
		return err
	}

	group, kind := "", ""
	if out.Object != nil {
		group, kind = out.Object.Group, out.Object.Kind
	}

	refused := func(ref string) bool { return kindName(ref) == kind }

	switch {
	case slices.ContainsFunc(refusedObjectKinds, refused):
		return fmt.Errorf("%s %s: kind %s is a record or a volume of one region; a package may not carry it", r.Kind, r.Name, kind)
	case slices.Contains(configurationObjectKinds, group+"/"+kind), slices.Contains(f.AllowedKinds, kind):
		return nil
	default:
		return fmt.Errorf("%s %s: kind %q is not a configuration kind and not in allowed_kinds; a package may not carry it", r.Kind, r.Name, group+"/"+kind)
	}
}
