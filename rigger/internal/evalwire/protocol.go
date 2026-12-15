// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package evalwire

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/rigger/resource"
)

// MaxFrame bounds one frame: the files of a stack within the limits of an
// engine, and the resources of its evaluation, fit many times.
const MaxFrame = 256 << 20

// ErrFrameTooLarge is a frame past MaxFrame.
var ErrFrameTooLarge = errors.New("a frame past the bound of the evaluation protocol")

// Limits are the limits of the engine the child evaluates with; StepsSetting
// names the setting of the host that sets Steps, for the error of an
// evaluation past it.
type Limits struct {
	ModuleBytes  int64         `json:"module_bytes"`
	FileBytes    int64         `json:"file_bytes"`
	Resources    int           `json:"resources"`
	Depth        int           `json:"depth"`
	Modules      int           `json:"modules"`
	Duration     time.Duration `json:"duration"`
	Steps        int           `json:"steps"`
	StepsSetting string        `json:"steps_setting,omitempty"`
}

// Input is a value of a variable with where it was written.
type Input struct {
	Value Value      `json:"value"`
	Range *hcl.Range `json:"range,omitempty"`
}

// Facts are the rigger.* of a module evaluated on its own.
type Facts struct {
	Release       string `json:"release"`
	Namespace     string `json:"namespace"`
	Region        string `json:"region"`
	ModuleName    string `json:"module_name"`
	ModuleVersion string `json:"module_version"`
}

// Request is one evaluation: of a stack or of a module.
type Request struct {
	Limits Limits         `json:"limits"`
	Stack  *StackRequest  `json:"stack,omitempty"`
	Module *ModuleRequest `json:"module,omitempty"`
}

// StackRequest evaluates a stack with the values of its variables; Existing
// are the generated values the stack has already, by the namespace they
// live in (eval.StackNamespaces) and their name. HostRegion is the region of
// the stack when it names none (lang.Stack.HostRegion), which its files do
// not carry.
type StackRequest struct {
	Tree       *StackTree                   `json:"tree"`
	Values     map[string]Input             `json:"values"`
	Existing   map[string]map[string]string `json:"existing,omitempty"`
	HostRegion string                       `json:"host_region,omitempty"`
}

// ModuleRequest evaluates a module for an install.
type ModuleRequest struct {
	Tree   *ModuleTree      `json:"tree"`
	Values map[string]Input `json:"values"`
	Facts  Facts            `json:"facts"`
}

// Response is the answer of a request: the diagnostics, and the result of
// an evaluation without errors.
type Response struct {
	Diagnostics []Diagnostic    `json:"diagnostics,omitempty"`
	Stack       *StackResponse  `json:"stack,omitempty"`
	Module      *ModuleResponse `json:"module,omitempty"`
}

// StackResponse is an evaluated stack. Namespaces are the namespaces of
// the generated values it uses, by name; Generated the values it generated
// now and those of its parts it carries over from the namespace of the
// stack, by name; Carry the names of those it carries over, in the order
// the evaluation read them.
type StackResponse struct {
	Releases   []Release         `json:"releases"`
	Secrets    []Secret          `json:"secrets,omitempty"`
	Used       []string          `json:"used,omitempty"`
	Missing    []string          `json:"missing,omitempty"`
	Namespaces map[string]string `json:"namespaces,omitempty"`
	Outputs    []Output          `json:"outputs,omitempty"`
	Generated  map[string]string `json:"generated,omitempty"`
	Carry      []string          `json:"carry,omitempty"`
}

// Release is an evaluated release of a stack. Block is the label of its
// module block, Part the part it is of (empty for one of the stack).
type Release struct {
	Block     string `json:"block"`
	Part      string `json:"part,omitempty"`
	Name      string `json:"name"`
	Enabled   bool   `json:"enabled"`
	Namespace string `json:"namespace"`
	// NamespaceUnknown is eval.ReleaseResult.NamespaceUnknown.
	NamespaceUnknown bool     `json:"namespace_unknown,omitempty"`
	Values           Value    `json:"values"`
	Vars             Value    `json:"vars"`
	Result           *Result  `json:"result,omitempty"`
	DependsOn        []string `json:"depends_on,omitempty"`
	Pending          bool     `json:"pending,omitempty"`
	// Plain is set for the release of the plain files of the stack, or of
	// the part, which has no block.
	Plain bool `json:"plain,omitempty"`
}

// Secret is a secret of secrets.hcl, of the namespace of the stack or of
// a part.
type Secret struct {
	Namespace string            `json:"namespace"`
	Path      string            `json:"path"`
	Items     map[string]string `json:"items,omitempty"`
	Overwrite bool              `json:"overwrite,omitempty"`
	Pending   bool              `json:"pending,omitempty"`
}

// ModuleResponse is an evaluated module and the object of its variables.
type ModuleResponse struct {
	Vars   Value   `json:"vars"`
	Result *Result `json:"result"`
}

// Result is the result of an evaluated module.
type Result struct {
	Resources    []Resource `json:"resources"`
	Outputs      []Output   `json:"outputs,omitempty"`
	OutputValues Value      `json:"output_values"`
}

// Resource is an evaluated resource; Secrets are its secret items in
// plain text: the pipe is between two processes of one host. Spec is
// carried as bytes, not as JSON within the frame, which would compact and
// escape it: the digest of a release is over it as the evaluation made it.
type Resource struct {
	Kind         resource.Kind     `json:"kind"`
	Name         string            `json:"name"`
	Spec         []byte            `json:"spec,omitempty"`
	Secrets      map[string]string `json:"secrets,omitempty"`
	Hook         *resource.Hook    `json:"hook,omitempty"`
	JobID        string            `json:"job_id,omitempty"`
	JobNamespace string            `json:"job_namespace,omitempty"`
	Block        string            `json:"block,omitempty"`
	Base         string            `json:"base,omitempty"`
	Key          Value             `json:"key"`
	Value        Value             `json:"value"`
}

// Output is an evaluated output; Value its JSON as bytes, as Resource.Spec.
type Output struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Value       []byte `json:"value,omitempty"`
	Sensitive   bool   `json:"sensitive,omitempty"`
}

// WriteFrame writes v as one frame: its length as four bytes, big endian,
// then its JSON.
func WriteFrame(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}

	if len(data) > MaxFrame {
		return fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, len(data))
	}

	var head [4]byte
	binary.BigEndian.PutUint32(head[:], uint32(len(data))) //nolint:gosec // G115: bounded by MaxFrame above

	if _, err := w.Write(head[:]); err != nil {
		return err
	}

	_, err = w.Write(data)

	return err
}

// ReadFrame reads one frame into v; io.EOF when the other end closed
// before a frame.
func ReadFrame(r io.Reader, v any) error {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return err
	}

	n := binary.BigEndian.Uint32(head[:])
	if n > MaxFrame {
		return fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, n)
	}

	data := make([]byte, n)
	if _, err := io.ReadFull(r, data); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}

		return err
	}

	return json.Unmarshal(data, v)
}
