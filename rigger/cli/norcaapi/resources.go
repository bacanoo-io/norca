// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// defaultIdentity names a resource whose spec leaves its name out. A job is
// named by its decoder; a binding rule has no name, its ID is the server's.
// A volume is named by its ID; its name is the name it shows.
func defaultIdentity(v reflect.Value, r resource.Resource) error {
	if r.Kind == resource.KindVolume {
		return defaultField(v, "ID", r.Name)
	}

	if r.Kind == resource.KindJob || r.Kind == resource.KindACLBindingRule {
		return nil
	}

	return defaultName(v, r.Name)
}

// defaultName sets the first of Name, Path and ID that the spec left out
// to the name of the resource. A resource with a key or of a child module
// has no name of its own to give.
func defaultName(v reflect.Value, name string) error {
	for _, field := range []string{"Name", "Path", "ID"} {
		f := v.FieldByName(field)
		if f.IsValid() && f.Kind() == reflect.String {
			return defaultField(v, field, name)
		}
	}

	return nil
}

// defaultField sets the string field of v to the name of the resource
// when the spec left it out. A resource with a key or of a child module
// has no name of its own to give.
func defaultField(v reflect.Value, field, name string) error {
	f := v.FieldByName(field)
	if !f.IsValid() || f.Kind() != reflect.String || f.String() != "" {
		return nil
	}

	if strings.ContainsAny(name, "[.") {
		return fmt.Errorf("a resource with for_each, count or of a child module writes its %s", strings.ToLower(field))
	}

	f.SetString(name)

	return nil
}

// clientSecretItem is the secret of an auth method (Resource.Secrets of the
// engine): its OIDC client secret.
const clientSecretItem = "oidc_client_secret" //nolint:gosec // G101: the name of an attribute, not a credential

// releaseSecrets are the secrets of a resource that a release request
// carries next to it: the secret items of a Variable, the client secret of
// an auth method, the secrets of a CSI volume.
type releaseSecrets struct {
	variable   *api.ReleaseVariableSecret
	authMethod *api.ReleaseAuthMethodSecret
	volume     *api.ReleaseVolumeSecret
}

// releaseResource maps an evaluated resource onto the resource of the
// release API. A job is the API job the decoder made. Every other kind is
// the value of its block (design 4.5), mapped onto Norca's API type of the
// kind by the hcl tags of the type, else by its field names (job_acl:
// JobACL): the format Norca reads for the kind is its schema. A Name or
// Path left out is the name of the resource, a Namespace left out the
// namespace of the release. The policies of an ACL role are their names.
func releaseResource(r resource.Resource, namespace string, secrets map[string]host.Sensitive) (*api.ReleaseResource, releaseSecrets, error) {
	out := &api.ReleaseResource{Type: string(r.Kind)}

	payload, ok := payloads[r.Kind]
	if !ok {
		return nil, releaseSecrets{}, fmt.Errorf("%s %s: the release API has no kind %s", r.Kind, r.Name, r.Kind)
	}

	target := payload(out)

	if handled, err := ownDecoding(r, out, namespace, secrets); handled {
		if err != nil {
			return nil, releaseSecrets{}, err
		}

		return out, releaseSecrets{}, nil
	}

	if err := decodeSpec(r, target); err != nil {
		return nil, releaseSecrets{}, fmt.Errorf("%s %s: %w", r.Kind, r.Name, err)
	}

	if err := defaults(reflect.ValueOf(target).Elem(), r, namespace); err != nil {
		return nil, releaseSecrets{}, fmt.Errorf("%s %s: %w", r.Kind, r.Name, err)
	}

	if r.Kind == resource.KindACLAuthMethod {
		return authMethodSecret(r, out, secrets)
	}

	if r.Kind == resource.KindVolume {
		return out, volumeSecret(out, secrets), nil
	}

	if r.Kind != resource.KindVariable || len(secrets) == 0 {
		return out, releaseSecrets{}, nil
	}

	secret := &api.ReleaseVariableSecret{Namespace: out.Variable.Namespace, Path: out.Variable.Path, Items: map[string]string{}}
	for name, s := range secrets {
		out.SecretKeys = append(out.SecretKeys, name)
		secret.Items[name] = s.Reveal()
	}

	return out, releaseSecrets{variable: secret}, nil
}

// ownDecoding builds the resources whose kind is not decoded by its schema;
// handled is false for the other kinds. The scheduler and the autopilot
// configuration are owned in part: the fields their block sets. A key of
// the Consul KV is its key and its value as the evaluation gives them
// (value_base64). None of them has a secret.
func ownDecoding(r resource.Resource, out *api.ReleaseResource, namespace string, secrets map[string]host.Sensitive) (handled bool, err error) {
	operator := r.Kind == resource.KindSchedulerConfig || r.Kind == resource.KindAutopilotConfig
	if !operator && r.Kind != resource.KindKVEntry {
		return false, nil
	}

	if len(secrets) > 0 {
		return true, fmt.Errorf("%s %s: a %s has no secret", r.Kind, r.Name, r.Kind)
	}

	if operator {
		err = operatorConfig(r, out)
	} else {
		err = kvEntry(r, out, namespace)
	}

	if err != nil {
		return true, fmt.Errorf("%s %s: %w", r.Kind, r.Name, err)
	}

	return true, nil
}

// authMethodSecret checks the auth method of a release and returns its
// client secret, which the release applies and never stores. Its
// max_token_ttl is required: Norca refuses a method without one.
func authMethodSecret(r resource.Resource, out *api.ReleaseResource, secrets map[string]host.Sensitive) (*api.ReleaseResource, releaseSecrets, error) {
	if out.ACLAuthMethod.MaxTokenTTL == 0 {
		return nil, releaseSecrets{}, fmt.Errorf("%s %s: max_token_ttl is required (a duration, as \"1h\")", r.Kind, r.Name)
	}

	s, ok := secrets[clientSecretItem]
	if len(secrets) > 1 || len(secrets) == 1 && !ok {
		return nil, releaseSecrets{}, fmt.Errorf("%s %s: an auth method has no secret but its %s", r.Kind, r.Name, clientSecretItem)
	}

	if !ok {
		return out, releaseSecrets{}, nil
	}

	return out, releaseSecrets{authMethod: &api.ReleaseAuthMethodSecret{
		Name: out.ACLAuthMethod.Name, OIDCClientSecret: s.Reveal(),
	}}, nil
}

// ResourceChecker checks a resource as the release API of Norca takes it
// (host.ResourceChecker): the mapping of releaseResource, which a plan and
// an apply run, without a cluster.
type ResourceChecker struct{}

var _ host.ResourceChecker = ResourceChecker{}

// CheckResource maps r onto the resource of a release in namespace, and
// returns why that fails. The secret items are named only: the check sends
// nothing.
func (ResourceChecker) CheckResource(_ context.Context, namespace string, r resource.Resource, secrets []string) error {
	items := make(map[string]host.Sensitive, len(secrets))
	for _, name := range secrets {
		items[name] = host.Sensitive{}
	}

	_, _, err := releaseResource(r, namespace, items)

	return err
}

// payloads set the payload of a resource of the release API for a kind,
// and return it to be decoded into.
var payloads = map[resource.Kind]func(*api.ReleaseResource) any{
	resource.KindJob:             func(r *api.ReleaseResource) any { r.Job = &api.Job{}; return r.Job },
	resource.KindNamespace:       func(r *api.ReleaseResource) any { r.Namespace = &api.Namespace{}; return r.Namespace },
	resource.KindQuota:           func(r *api.ReleaseResource) any { r.Quota = &api.QuotaSpec{}; return r.Quota },
	resource.KindNodePool:        func(r *api.ReleaseResource) any { r.NodePool = &api.NodePool{}; return r.NodePool },
	resource.KindACLPolicy:       func(r *api.ReleaseResource) any { r.ACLPolicy = &api.ACLPolicy{}; return r.ACLPolicy },
	resource.KindACLRole:         func(r *api.ReleaseResource) any { r.ACLRole = &api.ACLRole{}; return r.ACLRole },
	resource.KindACLAuthMethod:   func(r *api.ReleaseResource) any { r.ACLAuthMethod = &api.ACLAuthMethod{}; return r.ACLAuthMethod },
	resource.KindVariable:        func(r *api.ReleaseResource) any { r.Variable = &api.Variable{}; return r.Variable },
	resource.KindObjectKind:      func(r *api.ReleaseResource) any { r.ObjectKind = &api.ObjectKind{}; return r.ObjectKind },
	resource.KindAdmissionPolicy: func(r *api.ReleaseResource) any { r.AdmissionPolicy = &api.AdmissionPolicy{}; return r.AdmissionPolicy },
	resource.KindExternalService: func(r *api.ReleaseResource) any {
		r.ExternalService = &api.ExternalServiceItem{}
		return r.ExternalService
	},
	resource.KindACLBindingRule: func(r *api.ReleaseResource) any {
		r.ACLBindingRule = &api.ACLBindingRule{}
		return r.ACLBindingRule
	},
	resource.KindAdminNetworkPolicy: func(r *api.ReleaseResource) any {
		r.AdminNetworkPolicy = &api.AdminNetworkPolicy{}
		return r.AdminNetworkPolicy
	},
	resource.KindNetworkPolicy: func(r *api.ReleaseResource) any {
		r.NetworkPolicy = &api.NetworkPolicy{}
		return r.NetworkPolicy
	},
	resource.KindServiceIntention: func(r *api.ReleaseResource) any {
		r.ServiceIntention = &api.ServiceIntention{}
		return r.ServiceIntention
	},
	resource.KindVolume:  func(r *api.ReleaseResource) any { r.Volume = &api.CSIVolume{}; return r.Volume },
	resource.KindKVEntry: func(r *api.ReleaseResource) any { r.KVEntry = &api.ReleaseKVEntry{}; return r.KVEntry },
	resource.KindSchedulerConfig: func(r *api.ReleaseResource) any {
		r.SchedulerConfig = &api.ReleaseSchedulerConfig{}
		return r.SchedulerConfig
	},
	resource.KindAutopilotConfig: func(r *api.ReleaseResource) any {
		r.AutopilotConfig = &api.ReleaseAutopilotConfig{}
		return r.AutopilotConfig
	},
	resource.KindObject: func(r *api.ReleaseResource) any { r.Object = &api.CustomObject{}; return r.Object },
}

// Kinds are the kinds of resources the release API applies, in the order
// the server applies them: what an engine of a Norca host is given
// (rigger.WithKinds), so that a module of another kind fails its
// validation and not its apply.
func Kinds() []resource.Kind {
	return slices.DeleteFunc(resource.Builtin(), func(k resource.Kind) bool {
		_, ok := payloads[k]

		return !ok
	})
}

// decodeSpec decodes the spec of a resource into the API type: a job as
// it is, another kind with its keys mapped onto the fields of the type.
func decodeSpec(r resource.Resource, target any) error {
	if r.Kind == resource.KindJob {
		return json.Unmarshal(r.Spec, target)
	}

	// A kind ResourceDecoder decodes is in the encoding of the API already;
	// an engine without the decoder gives the value of the block, mapped
	// below.
	if slices.Contains(ResourceDecoder{}.Kinds(), r.Kind) {
		if err := decodeStrict(r.Spec, target); err == nil {
			return nil
		}
	}

	var value any

	dec := json.NewDecoder(bytes.NewReader(r.Spec))
	dec.UseNumber()

	if err := dec.Decode(&value); err != nil {
		return err
	}

	if r.Kind == resource.KindACLRole {
		if err := policyLinks(value); err != nil {
			return err
		}
	}

	mapped, err := mapKeys(value, reflect.TypeOf(target))
	if err != nil {
		return err
	}

	data, err := json.Marshal(mapped)
	if err != nil {
		return err
	}

	return decodeStrict(data, target)
}

// decodeStrict decodes data into the API type target and refuses a field that
// the type does not have.
func decodeStrict(data []byte, target any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()

	// An object decodes itself, out of the reach of the setting above: it is
	// decoded as a type without the method, which keeps the numbers alike.
	if obj, ok := target.(*api.CustomObject); ok {
		type object api.CustomObject

		dec.UseNumber()

		target = (*object)(obj)
	}

	return dec.Decode(target)
}

// policyLinks turns the policies of an ACL role, a list of policy names,
// into the links of the API type, in place.
func policyLinks(value any) error {
	role, ok := value.(map[string]any)
	if !ok {
		return nil
	}

	raw, ok := role["policies"]
	if !ok {
		return nil
	}

	names, ok := raw.([]any)
	if !ok {
		return errors.New("policies: a list of policy names is expected")
	}

	links := make([]any, 0, len(names))

	for i, n := range names {
		name, ok := n.(string)
		if !ok {
			return fmt.Errorf("policies: [%d] is not a policy name", i)
		}

		links = append(links, map[string]any{"name": name})
	}

	role["policies"] = links

	return nil
}

// mapKeys renames the keys of the objects of value to the JSON names of the
// fields of t that they stand for.
func mapKeys(value any, t reflect.Type) (any, error) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	switch v := value.(type) {
	case map[string]any:
		return mapObject(v, t)
	case []any:
		if t.Kind() == reflect.Interface {
			return v, nil
		}

		// A block under a condition is a dynamic block of one item or none
		// (design 4.3): its block, or none, where the kind has one.
		if t.Kind() == reflect.Struct && len(v) <= 1 {
			if len(v) == 0 {
				return nil, nil
			}

			return mapKeys(v[0], t)
		}

		if t.Kind() != reflect.Slice {
			return nil, fmt.Errorf("a list where a %s is expected", t.Kind())
		}

		out := make([]any, len(v))

		for i, item := range v {
			mapped, err := mapKeys(item, t.Elem())
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}

			out[i] = mapped
		}

		return out, nil
	default:
		return value, nil
	}
}

// mapObject maps an object onto a struct, a map or an interface.
func mapObject(v map[string]any, t reflect.Type) (any, error) {
	if t.Kind() == reflect.Struct {
		return mapStruct(v, t)
	}

	if t.Kind() == reflect.Interface {
		return v, nil
	}

	if t.Kind() != reflect.Map {
		return nil, fmt.Errorf("an object where a %s is expected", t.Kind())
	}

	out := map[string]any{}

	for k, item := range v {
		mapped, err := mapKeys(item, t.Elem())
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}

		out[k] = mapped
	}

	return out, nil
}

// mapStruct maps the keys of an object onto the fields of a struct. A
// block written once where the field is a list becomes a list of one.
func mapStruct(v map[string]any, t reflect.Type) (map[string]any, error) {
	out := map[string]any{}

	for k, item := range v {
		f, ok := fieldFor(t, k)
		if !ok {
			return nil, fmt.Errorf("unknown attribute %s", k)
		}

		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}

		if obj, isObj := item.(map[string]any); isObj && ft.Kind() == reflect.Slice && ft.Elem().Kind() != reflect.Uint8 {
			item = []any{obj}
		}

		mapped, err := mapKeys(item, f.Type)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}

		out[jsonName(f)] = mapped
	}

	return out, nil
}

// fieldFor finds the field of t that the key k of a block stands for: by
// its hcl tag, by its JSON name, else by its name without the underscores
// of k.
func fieldFor(t reflect.Type, k string) (reflect.StructField, bool) {
	plain := strings.ReplaceAll(k, "_", "")

	var byName *reflect.StructField

	for f := range t.Fields() {
		if !f.IsExported() {
			continue
		}

		if tag, _, _ := strings.Cut(f.Tag.Get("hcl"), ","); tag == k {
			return f, true
		}

		if tag, _, _ := strings.Cut(f.Tag.Get("json"), ","); tag == k {
			return f, true
		}

		if byName == nil && strings.EqualFold(f.Name, plain) {
			byName = &f
		}
	}

	if byName != nil {
		return *byName, true
	}

	return reflect.StructField{}, false
}

// jsonName is the key encoding/json reads a field by.
func jsonName(f reflect.StructField) string {
	if tag, _, _ := strings.Cut(f.Tag.Get("json"), ","); tag != "" && tag != "-" {
		return tag
	}

	return f.Name
}

// defaults sets the name of a resource and the namespace of the release
// where the spec leaves them out, the namespace of the job of a job_acl
// too.
func defaults(v reflect.Value, r resource.Resource, namespace string) error {
	if err := defaultIdentity(v, r); err != nil {
		return err
	}

	if f := v.FieldByName("Namespace"); f.IsValid() && f.Kind() == reflect.String && f.String() == "" && r.Kind != resource.KindNamespace {
		f.SetString(namespace)
	}

	if r.Kind == resource.KindJob {
		if f := v.FieldByName("Namespace"); f.IsValid() && f.Kind() == reflect.Pointer && f.IsNil() {
			f.Set(reflect.ValueOf(&namespace))
		}
	}

	defaultJobACL(v, namespace)

	return nil
}

// defaultJobACL gives the job of a job_acl the release's namespace unless
// it names another: Norca binds a policy to a job ID only with a
// namespace.
func defaultJobACL(v reflect.Value, namespace string) {
	p, ok := reflect.TypeAssert[*api.ACLPolicy](v.Addr())
	if ok && p.JobACL != nil && p.JobACL.JobID != "" && p.JobACL.Namespace == "" {
		p.JobACL.Namespace = namespace
	}
}
