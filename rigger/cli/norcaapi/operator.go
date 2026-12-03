// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norcaapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/api"

	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// serverFields are the attributes of the scheduler configuration of the
// API that the servers set and no release does.
var serverFields = []string{"create_index", "modify_index"}

// operatorConfig maps the value of a scheduler_config or autopilot_config
// block onto the payload of the release API: the release owns the fields
// the block sets (Fields), by their names in the block, a field of the
// preemption_config block of the scheduler as
// "preemption_config.<name>"; their values are mapped onto the API type of
// the configuration by the names of its fields. A null attribute is one not
// set. The servers check the names and the values.
func operatorConfig(r resource.Resource, out *api.ReleaseResource) error {
	var value map[string]any
	if err := json.Unmarshal(r.Spec, &value); err != nil {
		return err
	}

	fields, set, err := operatorFields(value)
	if err != nil {
		return err
	}

	if len(fields) == 0 {
		return errors.New("the block sets no field")
	}

	var target any

	if r.Kind == resource.KindSchedulerConfig {
		cfg := &api.SchedulerConfiguration{}
		out.SchedulerConfig.Fields, out.SchedulerConfig.Config, target = fields, cfg, cfg
	} else {
		cfg := &api.ReleaseAutopilotSettings{}
		out.AutopilotConfig.Fields, out.AutopilotConfig.Config, target = fields, cfg, cfg
	}

	mapped, err := mapKeys(set, reflect.TypeOf(target))
	if err != nil {
		return err
	}

	data, err := json.Marshal(mapped)
	if err != nil {
		return err
	}

	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()

	return dec.Decode(target)
}

// operatorFields returns the fields a block of a configuration sets, sorted,
// and the value of the block without its null attributes.
func operatorFields(value map[string]any) ([]string, map[string]any, error) {
	var fields []string

	set := map[string]any{}

	for _, k := range slices.Sorted(maps.Keys(value)) {
		v := value[k]
		if v == nil {
			continue
		}

		if slices.Contains(serverFields, k) {
			return nil, nil, fmt.Errorf("%s is set by the servers, not by a release", k)
		}

		// A block, once or as the one block of a dynamic block.
		if list, ok := v.([]any); ok && len(list) <= 1 {
			if len(list) == 0 {
				continue
			}

			v = list[0]
		}

		inner, ok := v.(map[string]any)
		if !ok {
			fields = append(fields, k)
			set[k] = v

			continue
		}

		block := map[string]any{}

		for _, ik := range slices.Sorted(maps.Keys(inner)) {
			if inner[ik] != nil {
				fields = append(fields, k+"."+ik)
				block[ik] = inner[ik]
			}
		}

		if len(block) > 0 {
			set[k] = block
		}
	}

	slices.Sort(fields)

	return fields, set, nil
}

// volumeSecret returns the secrets of a CSI volume, which the release
// applies and never stores (design 6.3): those of its secrets block, which
// the evaluation took out of the spec.
func volumeSecret(out *api.ReleaseResource, secrets map[string]host.Sensitive) releaseSecrets {
	if len(secrets) == 0 {
		return releaseSecrets{}
	}

	s := &api.ReleaseVolumeSecret{Namespace: out.Volume.Namespace, ID: out.Volume.ID, Secrets: api.CSISecrets{}}
	for name, v := range secrets {
		s.Secrets[name] = v.Reveal()
	}

	return releaseSecrets{volume: s}
}
