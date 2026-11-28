// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package evalwire

import (
	"fmt"

	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/internal/eval"
	"github.com/bacanoo-io/norca/rigger/internal/lang"
)

// EncodeInputs puts the values of variables on the wire.
func EncodeInputs(in map[string]eval.Input) (map[string]Input, error) {
	out := make(map[string]Input, len(in))

	for name, v := range in {
		w, err := EncodeValue(v.Value)
		if err != nil {
			return nil, fmt.Errorf("the value of %s: %w", name, err)
		}

		out[name] = Input{Value: w, Range: v.Range}
	}

	return out, nil
}

// DecodeInputs takes the values of variables off the wire.
func DecodeInputs(in map[string]Input) (map[string]eval.Input, error) {
	out := make(map[string]eval.Input, len(in))

	for name, w := range in {
		v, err := w.Value.Decode()
		if err != nil {
			return nil, fmt.Errorf("the value of %s: %w", name, err)
		}

		out[name] = eval.Input{Value: v, Range: w.Range}
	}

	return out, nil
}

// EncodeFacts and Decode carry the facts of an install.
func EncodeFacts(f eval.Facts) Facts { return Facts(f) }

// Decode takes the facts off the wire.
func (f Facts) Decode() eval.Facts { return eval.Facts(f) }

// EncodeResult puts an evaluated module on the wire.
func EncodeResult(r *eval.Result) (*Result, error) {
	if r == nil {
		return nil, nil
	}

	ov, err := EncodeValue(r.OutputValues)
	if err != nil {
		return nil, fmt.Errorf("the outputs: %w", err)
	}

	out := &Result{Resources: make([]Resource, 0, len(r.Resources)), OutputValues: ov}

	for i := range r.Resources {
		w, err := encodeResource(&r.Resources[i])
		if err != nil {
			return nil, fmt.Errorf("the resource %s: %w", r.Resources[i].Name, err)
		}

		out.Resources = append(out.Resources, w)
	}

	for _, o := range r.Outputs {
		out.Outputs = append(out.Outputs, encodeOutput(o))
	}

	return out, nil
}

// encodeResource puts an evaluated resource on the wire.
func encodeResource(res *eval.Resource) (Resource, error) {
	w := Resource{
		Kind: res.Kind, Name: res.Name, Spec: res.Spec, Hook: res.Hook,
		JobID: res.JobID, JobNamespace: res.JobNamespace, Block: res.Block, Base: res.Base,
	}

	if len(res.Secrets) > 0 {
		w.Secrets = make(map[string]string, len(res.Secrets))
		for k, v := range res.Secrets {
			w.Secrets[k] = v.Reveal()
		}
	}

	var err error

	if w.Key, err = EncodeValue(res.Key); err != nil {
		return Resource{}, fmt.Errorf("the key: %w", err)
	}

	if w.Value, err = EncodeValue(res.Value); err != nil {
		return Resource{}, fmt.Errorf("the value: %w", err)
	}

	return w, nil
}

// encodeOutput puts an evaluated output on the wire.
func encodeOutput(o eval.Output) Output {
	return Output{Name: o.Name, Description: o.Description, Value: o.Value, Sensitive: o.Sensitive}
}

// decode takes an evaluated output off the wire.
func (o Output) decode() eval.Output {
	return eval.Output{Name: o.Name, Description: o.Description, Value: o.Value, Sensitive: o.Sensitive}
}

// Decode takes an evaluated module off the wire.
func (r *Result) Decode() (*eval.Result, error) {
	if r == nil {
		return nil, nil
	}

	ov, err := r.OutputValues.Decode()
	if err != nil {
		return nil, fmt.Errorf("the outputs: %w", err)
	}

	out := &eval.Result{Resources: make([]eval.Resource, 0, len(r.Resources)), OutputValues: ov}

	for i := range r.Resources {
		res, err := r.Resources[i].decode()
		if err != nil {
			return nil, fmt.Errorf("the resource %s: %w", r.Resources[i].Name, err)
		}

		out.Resources = append(out.Resources, res)
	}

	for _, o := range r.Outputs {
		out.Outputs = append(out.Outputs, o.decode())
	}

	return out, nil
}

// decode takes an evaluated resource off the wire.
func (w *Resource) decode() (eval.Resource, error) {
	res := eval.Resource{
		Kind: w.Kind, Name: w.Name, Spec: w.Spec, Hook: w.Hook,
		JobID: w.JobID, JobNamespace: w.JobNamespace, Block: w.Block, Base: w.Base,
	}

	if len(w.Secrets) > 0 {
		res.Secrets = make(map[string]host.Sensitive, len(w.Secrets))
		for k, v := range w.Secrets {
			res.Secrets[k] = host.NewSensitive(v)
		}
	}

	var err error

	if res.Key, err = w.Key.Decode(); err != nil {
		return eval.Resource{}, fmt.Errorf("the key: %w", err)
	}

	if res.Value, err = w.Value.Decode(); err != nil {
		return eval.Resource{}, fmt.Errorf("the value: %w", err)
	}

	return res, nil
}

// EncodeStackResult puts an evaluated stack on the wire; the generated
// values are the caller's to add (StackResponse.Generated, Carry).
func EncodeStackResult(res *eval.StackResult) (*StackResponse, error) {
	out := &StackResponse{Used: res.Generated, Missing: res.Missing, Namespaces: res.Namespaces}

	for _, rr := range res.Releases {
		values, err := EncodeValue(rr.Values)
		if err != nil {
			return nil, fmt.Errorf("the values of the release %s: %w", rr.Name, err)
		}

		vars, err := EncodeValue(rr.Vars)
		if err != nil {
			return nil, fmt.Errorf("the variables of the release %s: %w", rr.Name, err)
		}

		result, err := EncodeResult(rr.Result)
		if err != nil {
			return nil, fmt.Errorf("the release %s: %w", rr.Name, err)
		}

		w := Release{
			Block: rr.Release.Name, Name: rr.Name, Enabled: rr.Enabled, Namespace: rr.Namespace,
			Values: values, Vars: vars, Result: result, DependsOn: rr.DependsOn, Pending: rr.Pending,
		}
		if rr.Part != nil {
			w.Part = rr.Part.Name
		}

		out.Releases = append(out.Releases, w)
	}

	for _, sec := range res.Secrets {
		out.Secrets = append(out.Secrets, Secret(sec))
	}

	for _, o := range res.Outputs {
		out.Outputs = append(out.Outputs, encodeOutput(o))
	}

	return out, nil
}

// Decode takes an evaluated stack off the wire; each release points at its
// block of s, the stack the engine loaded, and at its part there.
func (r *StackResponse) Decode(s *lang.Stack) (*eval.StackResult, error) {
	out := &eval.StackResult{Generated: r.Used, Missing: r.Missing, Namespaces: r.Namespaces}

	for _, w := range r.Releases {
		part, block, err := findRelease(s, w.Part, w.Block)
		if err != nil {
			return nil, err
		}

		values, err := w.Values.Decode()
		if err != nil {
			return nil, fmt.Errorf("the values of the release %s: %w", w.Name, err)
		}

		vars, err := w.Vars.Decode()
		if err != nil {
			return nil, fmt.Errorf("the variables of the release %s: %w", w.Name, err)
		}

		result, err := w.Result.Decode()
		if err != nil {
			return nil, fmt.Errorf("the release %s: %w", w.Name, err)
		}

		out.Releases = append(out.Releases, &eval.ReleaseResult{
			Release: block, Name: w.Name, Enabled: w.Enabled, Namespace: w.Namespace,
			Values: values, Vars: vars, Result: result, DependsOn: w.DependsOn, Pending: w.Pending, Part: part,
		})
	}

	for _, sec := range r.Secrets {
		out.Secrets = append(out.Secrets, eval.StackSecret(sec))
	}

	for _, o := range r.Outputs {
		out.Outputs = append(out.Outputs, o.decode())
	}

	return out, nil
}

// findRelease is the block of a release of s, or of one of its parts with
// that part.
func findRelease(s *lang.Stack, partName, name string) (*lang.StackPart, *lang.StackRelease, error) {
	var part *lang.StackPart

	releases := s.Releases

	if partName != "" {
		releases = nil

		for _, p := range s.Parts {
			if p.Name == partName && p.Stack != nil {
				part, releases = p, p.Stack.Releases
			}
		}
	}

	for _, r := range releases {
		if r.Name == name {
			return part, r, nil
		}
	}

	if partName != "" {
		name = partName + "-" + name
	}

	return nil, nil, fmt.Errorf("the child evaluated a release %s the stack does not have", name)
}
